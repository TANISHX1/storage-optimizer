package ml

import (
	"fmt"
	"math"
	"sort"
	"time"

	"dentry/go-core/internal/models"
)

const (
	DefaultMinSnapshots  = 5
	DefaultMinHistoryDay = 2.0
	DefaultForecastDays  = 30
	CapacityForecastDays = 365
)

// ForecastPoint represents one predicted future storage observation.
type ForecastPoint struct {
	Date           time.Time `json:"date"`
	PredictedBytes float64   `json:"predicted_bytes"`
	LowerBound     *float64  `json:"lower_bound,omitempty"`
	UpperBound     *float64  `json:"upper_bound,omitempty"`
}

// ModelMetrics holds validation error scores from holdout evaluation.
type ModelMetrics struct {
	ModelName   string  `json:"model_name"`
	MAEBytes    float64 `json:"mae_bytes"`
	RMSEBytes   float64 `json:"rmse_bytes"`
	MAPEPercent float64 `json:"mape_percent"`
}

// ForecastResult summarizes the winning model and its predictions.
type ForecastResult struct {
	Status             string          `json:"status"` // "ready" or "warming_up"
	Root               string          `json:"root,omitempty"`
	Model              string          `json:"model,omitempty"`
	SnapshotsUsed      int             `json:"snapshots_used"`
	SnapshotsRequired  int             `json:"snapshots_required"`
	HistoryDays        float64         `json:"history_days"`
	Message            string          `json:"message,omitempty"`
	MAEBytes           float64         `json:"mae_bytes,omitempty"`
	RMSEBytes          float64         `json:"rmse_bytes,omitempty"`
	MAPEPercent        float64         `json:"mape_percent,omitempty"`
	DailyGrowthBytes   float64         `json:"daily_growth_bytes"`
	ForecastPoints     []ForecastPoint `json:"forecast_points,omitempty"`
	EvaluatedModels    []ModelMetrics  `json:"evaluated_models,omitempty"`
}

// GrowthMetrics captures descriptive growth statistics from historical snapshots.
type GrowthMetrics struct {
	CurrentBytes         int64   `json:"current_bytes"`
	CurrentFiles         int64   `json:"current_files"`
	TotalGrowthBytes     int64   `json:"total_growth_bytes"`
	TotalGrowthPercent   float64 `json:"total_growth_percent"`
	AverageDailyBytes    float64 `json:"average_daily_growth_bytes"`
	WeeklyGrowthBytes    float64 `json:"weekly_growth_rate_bytes"`
	GrowthVolatilityByte float64 `json:"growth_volatility_bytes"`
	SnapshotCount        int     `json:"snapshot_count"`
}

// CapacityPrediction estimates when disk thresholds will be crossed.
type CapacityPrediction struct {
	TotalCapacityBytes        uint64     `json:"total_capacity_bytes"`
	CurrentBytes              int64      `json:"current_bytes"`
	CurrentUtilizationPercent float64    `json:"current_utilization_percent"`
	Threshold90Bytes          uint64     `json:"threshold_90_bytes"`
	Threshold100Bytes         uint64     `json:"threshold_100_bytes"`
	DateAt90Percent           *time.Time `json:"date_at_90_percent,omitempty"`
	DateAt100Percent          *time.Time `json:"date_at_100_percent,omitempty"`
	DaysUntil90Percent        *float64   `json:"days_until_90_percent,omitempty"`
	DaysUntil100Percent       *float64   `json:"days_until_100_percent,omitempty"`
}

type forecaster interface {
	name() string
	fit(snaps []models.ScanSnapshot) error
	predict(dates []time.Time) ([]float64, error)
}

// --- Linear Regression (OLS) ---

type linearModel struct {
	startTime time.Time
	slope     float64
	intercept float64
}

func (m *linearModel) name() string { return "Linear Regression" }

func (m *linearModel) fit(snaps []models.ScanSnapshot) error {
	if len(snaps) < 2 {
		return fmt.Errorf("linear regression requires at least 2 snapshots")
	}
	m.startTime = snaps[0].ScannedAt
	n := float64(len(snaps))
	var sumX, sumY, sumXY, sumXX float64
	for _, s := range snaps {
		x := s.ScannedAt.Sub(m.startTime).Seconds() / 86400.0
		y := float64(s.TotalBytes)
		sumX += x
		sumY += y
		sumXY += x * y
		sumXX += x * x
	}
	denom := n*sumXX - sumX*sumX
	if denom == 0 {
		m.slope = 0
		m.intercept = sumY / n
		return nil
	}
	m.slope = (n*sumXY - sumX*sumY) / denom
	m.intercept = (sumY - m.slope*sumX) / n
	return nil
}

func (m *linearModel) predict(dates []time.Time) ([]float64, error) {
	out := make([]float64, len(dates))
	for i, d := range dates {
		x := d.Sub(m.startTime).Seconds() / 86400.0
		v := m.intercept + m.slope*x
		if v < 0 {
			v = 0
		}
		out[i] = v
	}
	return out, nil
}

// --- Degree-2 Polynomial Regression (Normal Equations + Gaussian Elimination) ---

type poly2Model struct {
	startTime time.Time
	coeffs    [3]float64 // c0 + c1*x + c2*x^2
}

func (m *poly2Model) name() string { return "Polynomial Regression (degree=2)" }

func (m *poly2Model) fit(snaps []models.ScanSnapshot) error {
	if len(snaps) < 3 {
		return fmt.Errorf("polynomial regression requires at least 3 snapshots")
	}
	m.startTime = snaps[0].ScannedAt
	var s0, s1, s2, s3, s4 float64
	var t0, t1, t2 float64
	for _, s := range snaps {
		x := s.ScannedAt.Sub(m.startTime).Seconds() / 86400.0
		y := float64(s.TotalBytes)
		x2 := x * x
		s0 += 1
		s1 += x
		s2 += x2
		s3 += x2 * x
		s4 += x2 * x2
		t0 += y
		t1 += x * y
		t2 += x2 * y
	}
	a := [3][4]float64{
		{s0, s1, s2, t0},
		{s1, s2, s3, t1},
		{s2, s3, s4, t2},
	}
	c, ok := solve3x3(a)
	if !ok {
		return fmt.Errorf("singular matrix in polynomial regression")
	}
	m.coeffs = c
	return nil
}

func solve3x3(a [3][4]float64) ([3]float64, bool) {
	var res [3]float64
	for col := 0; col < 3; col++ {
		pivot := col
		for r := col + 1; r < 3; r++ {
			if math.Abs(a[r][col]) > math.Abs(a[pivot][col]) {
				pivot = r
			}
		}
		if math.Abs(a[pivot][col]) < 1e-12 {
			return res, false
		}
		a[col], a[pivot] = a[pivot], a[col]
		div := a[col][col]
		for j := col; j < 4; j++ {
			a[col][j] /= div
		}
		for r := 0; r < 3; r++ {
			if r == col {
				continue
			}
			factor := a[r][col]
			for j := col; j < 4; j++ {
				a[r][j] -= factor * a[col][j]
			}
		}
	}
	for i := 0; i < 3; i++ {
		if math.IsNaN(a[i][3]) || math.IsInf(a[i][3], 0) {
			return res, false
		}
		res[i] = a[i][3]
	}
	return res, true
}

func (m *poly2Model) predict(dates []time.Time) ([]float64, error) {
	out := make([]float64, len(dates))
	for i, d := range dates {
		x := d.Sub(m.startTime).Seconds() / 86400.0
		v := m.coeffs[0] + m.coeffs[1]*x + m.coeffs[2]*x*x
		if v < 0 {
			v = 0
		}
		out[i] = v
	}
	return out, nil
}

// --- Holt's Additive Damped-Trend Exponential Smoothing ---

type holtDampedModel struct {
	lastTime time.Time
	level    float64
	trend    float64
	phi      float64
}

func (m *holtDampedModel) name() string { return "Holt Damped Trend" }

func (m *holtDampedModel) fit(snaps []models.ScanSnapshot) error {
	if len(snaps) < 4 {
		return fmt.Errorf("holt damped trend requires at least 4 snapshots")
	}
	alpha, beta, phi := 0.3, 0.1, 0.98
	m.phi = phi
	m.lastTime = snaps[len(snaps)-1].ScannedAt
	level := float64(snaps[0].TotalBytes)
	totalDays := snaps[len(snaps)-1].ScannedAt.Sub(snaps[0].ScannedAt).Seconds() / 86400.0
	if totalDays <= 0 {
		totalDays = float64(len(snaps) - 1)
	}
	trend := (float64(snaps[len(snaps)-1].TotalBytes) - float64(snaps[0].TotalBytes)) / totalDays
	for i := 1; i < len(snaps); i++ {
		val := float64(snaps[i].TotalBytes)
		newLevel := alpha*val + (1-alpha)*(level+phi*trend)
		trend = beta*(newLevel-level) + (1-beta)*phi*trend
		level = newLevel
	}
	m.level = level
	m.trend = trend
	return nil
}

func (m *holtDampedModel) predict(dates []time.Time) ([]float64, error) {
	out := make([]float64, len(dates))
	for i, d := range dates {
		h := d.Sub(m.lastTime).Seconds() / 86400.0
		if h <= 0 {
			v := m.level
			if v < 0 {
				v = 0
			}
			out[i] = v
			continue
		}
		// Geometric sum of phi^1 .. phi^h approximated smoothly for continuous h.
		cumPhi := m.phi * (1 - math.Pow(m.phi, h)) / (1 - m.phi)
		v := m.level + cumPhi*m.trend
		if v < 0 {
			v = 0
		}
		out[i] = v
	}
	return out, nil
}

// --- Helpers & Orchestration ---

// FilterValidSnapshots keeps only positive snapshots matching root (if non-empty), sorted chronologically.
func FilterValidSnapshots(snapshots []models.ScanSnapshot, root string) []models.ScanSnapshot {
	out := make([]models.ScanSnapshot, 0, len(snapshots))
	for _, s := range snapshots {
		if s.TotalFiles <= 0 || s.TotalBytes <= 0 {
			continue
		}
		if root != "" && s.RootPath != root {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ScannedAt.Before(out[j].ScannedAt)
	})
	return out
}

// HistorySpanDays returns elapsed days between earliest and latest snapshot.
func HistorySpanDays(snaps []models.ScanSnapshot) float64 {
	if len(snaps) < 2 {
		return 0
	}
	return snaps[len(snaps)-1].ScannedAt.Sub(snaps[0].ScannedAt).Seconds() / 86400.0
}

// CalculateGrowthMetrics summarizes observed growth from sorted snapshots.
func CalculateGrowthMetrics(snapshots []models.ScanSnapshot) (GrowthMetrics, error) {
	if len(snapshots) == 0 {
		return GrowthMetrics{}, fmt.Errorf("at least one snapshot is required")
	}
	snaps := make([]models.ScanSnapshot, len(snapshots))
	copy(snaps, snapshots)
	sort.Slice(snaps, func(i, j int) bool {
		return snaps[i].ScannedAt.Before(snaps[j].ScannedAt)
	})
	earliest, latest := snaps[0], snaps[len(snaps)-1]
	totalGrowth := latest.TotalBytes - earliest.TotalBytes
	totalPct := 0.0
	if earliest.TotalBytes > 0 {
		totalPct = (float64(totalGrowth) / float64(earliest.TotalBytes)) * 100.0
	}

	var rates []float64
	for i := 1; i < len(snaps); i++ {
		days := snaps[i].ScannedAt.Sub(snaps[i-1].ScannedAt).Seconds() / 86400.0
		if days <= 0 {
			continue
		}
		rates = append(rates, float64(snaps[i].TotalBytes-snaps[i-1].TotalBytes)/days)
	}
	var avg, vol float64
	if len(rates) > 0 {
		for _, r := range rates {
			avg += r
		}
		avg /= float64(len(rates))
		var variance float64
		for _, r := range rates {
			d := r - avg
			variance += d * d
		}
		vol = math.Sqrt(variance / float64(len(rates)))
	}

	return GrowthMetrics{
		CurrentBytes:         latest.TotalBytes,
		CurrentFiles:         latest.TotalFiles,
		TotalGrowthBytes:     totalGrowth,
		TotalGrowthPercent:   totalPct,
		AverageDailyBytes:    avg,
		WeeklyGrowthBytes:    avg * 7,
		GrowthVolatilityByte: vol,
		SnapshotCount:        len(snaps),
	}, nil
}

// RunForecast validates history, evaluates candidate models on holdout data,
// selects the lowest-MAE valid model, refits on all valid snapshots, and forecasts forecastDays ahead.
func RunForecast(snapshots []models.ScanSnapshot, root string, forecastDays int, validationSize int) ForecastResult {
	if forecastDays <= 0 {
		forecastDays = DefaultForecastDays
	}
	if validationSize <= 0 {
		validationSize = 3
	}

	valid := FilterValidSnapshots(snapshots, root)
	required := DefaultMinSnapshots
	if validationSize+1 > required {
		required = validationSize + 1
	}
	historyDays := HistorySpanDays(valid)

	if len(valid) < required {
		return ForecastResult{
			Status:            "warming_up",
			Root:              root,
			SnapshotsUsed:     len(valid),
			SnapshotsRequired: required,
			HistoryDays:       historyDays,
			Message:           fmt.Sprintf("Only %d valid snapshots for %q; need at least %d.", len(valid), rootLabel(root), required),
		}
	}
	if historyDays < DefaultMinHistoryDay {
		return ForecastResult{
			Status:            "warming_up",
			Root:              root,
			SnapshotsUsed:     len(valid),
			SnapshotsRequired: required,
			HistoryDays:       historyDays,
			Message:           fmt.Sprintf("Only %.2f days of history for %q; need at least %.0f days.", historyDays, rootLabel(root), DefaultMinHistoryDay),
		}
	}

	train := valid[:len(valid)-validationSize]
	test := valid[len(valid)-validationSize:]
	testDates := make([]time.Time, len(test))
	actual := make([]float64, len(test))
	for i, s := range test {
		testDates[i] = s.ScannedAt
		actual[i] = float64(s.TotalBytes)
	}

	makeCandidates := func() []forecaster {
		return []forecaster{
			&linearModel{},
			&poly2Model{},
			&holtDampedModel{},
		}
	}

	var evals []ModelMetrics
	bestIdx := -1
	bestMAE := math.Inf(1)
	for i, c := range makeCandidates() {
		if err := c.fit(train); err != nil {
			continue
		}
		preds, err := c.predict(testDates)
		if err != nil || !allFiniteNonNeg(preds) {
			continue
		}
		mae, rmse, mape := calcErrors(actual, preds)
		evals = append(evals, ModelMetrics{
			ModelName:   c.name(),
			MAEBytes:    mae,
			RMSEBytes:   rmse,
			MAPEPercent: mape,
		})
		if mae < bestMAE {
			bestMAE = mae
			bestIdx = i
		}
	}

	if bestIdx < 0 {
		return ForecastResult{
			Status:            "warming_up",
			Root:              root,
			SnapshotsUsed:     len(valid),
			SnapshotsRequired: required,
			HistoryDays:       historyDays,
			Message:           "No forecasting model produced valid predictions for current snapshot history.",
		}
	}

	winner := makeCandidates()[bestIdx]
	if err := winner.fit(valid); err != nil {
		return ForecastResult{
			Status:            "warming_up",
			Root:              root,
			SnapshotsUsed:     len(valid),
			SnapshotsRequired: required,
			HistoryDays:       historyDays,
			Message:           fmt.Sprintf("Failed to refit winning model: %v", err),
		}
	}

	lastDate := valid[len(valid)-1].ScannedAt
	futureDates := make([]time.Time, forecastDays)
	for i := 0; i < forecastDays; i++ {
		futureDates[i] = lastDate.Add(time.Duration(i+1) * 24 * time.Hour)
	}
	preds, err := winner.predict(futureDates)
	if err != nil || !allFiniteNonNeg(preds) {
		return ForecastResult{
			Status:            "warming_up",
			Root:              root,
			SnapshotsUsed:     len(valid),
			SnapshotsRequired: required,
			HistoryDays:       historyDays,
			Message:           "Winning model produced invalid future predictions.",
		}
	}

	// Find winner's metrics
	var winMetrics ModelMetrics
	for _, m := range evals {
		if m.ModelName == winner.name() {
			winMetrics = m
			break
		}
	}

	// Estimate residual std-dev for simple 95% CI band (+/- 1.96 * RMSE)
	points := make([]ForecastPoint, forecastDays)
	margin := 1.96 * winMetrics.RMSEBytes
	for i, d := range futureDates {
		lo := math.Max(0, preds[i]-margin)
		hi := preds[i] + margin
		points[i] = ForecastPoint{
			Date:           d,
			PredictedBytes: preds[i],
			LowerBound:     &lo,
			UpperBound:     &hi,
		}
	}

	growth, _ := CalculateGrowthMetrics(valid)
	dailyGrowth := growth.AverageDailyBytes
	if len(points) >= 2 {
		span := points[len(points)-1].Date.Sub(lastDate).Seconds() / 86400.0
		if span > 0 {
			projectedDaily := (points[len(points)-1].PredictedBytes - float64(valid[len(valid)-1].TotalBytes)) / span
			if !math.IsNaN(projectedDaily) && !math.IsInf(projectedDaily, 0) {
				dailyGrowth = projectedDaily
			}
		}
	}

	return ForecastResult{
		Status:            "ready",
		Root:              root,
		Model:             winner.name(),
		SnapshotsUsed:     len(valid),
		SnapshotsRequired: required,
		HistoryDays:       historyDays,
		Message:           fmt.Sprintf("Forecast generated using %s.", winner.name()),
		MAEBytes:          winMetrics.MAEBytes,
		RMSEBytes:         winMetrics.RMSEBytes,
		MAPEPercent:       winMetrics.MAPEPercent,
		DailyGrowthBytes:  dailyGrowth,
		ForecastPoints:    points,
		EvaluatedModels:   evals,
	}
}

// PredictCapacity computes current utilization and projected dates to reach 90% and 100%.
func PredictCapacity(currentBytes int64, currentDate time.Time, totalCapacity uint64, points []ForecastPoint) (CapacityPrediction, error) {
	if totalCapacity == 0 {
		return CapacityPrediction{}, fmt.Errorf("total capacity must be greater than zero")
	}
	if currentBytes < 0 {
		return CapacityPrediction{}, fmt.Errorf("current bytes cannot be negative")
	}
	thresh90 := uint64(float64(totalCapacity) * 0.90)
	thresh100 := totalCapacity
	util := (float64(currentBytes) / float64(totalCapacity)) * 100.0

	pred := CapacityPrediction{
		TotalCapacityBytes:        totalCapacity,
		CurrentBytes:              currentBytes,
		CurrentUtilizationPercent: util,
		Threshold90Bytes:          thresh90,
		Threshold100Bytes:         thresh100,
	}
	for _, p := range points {
		if pred.DateAt90Percent == nil && p.PredictedBytes >= float64(thresh90) {
			t := p.Date
			days := t.Sub(currentDate).Seconds() / 86400.0
			pred.DateAt90Percent = &t
			pred.DaysUntil90Percent = &days
		}
		if pred.DateAt100Percent == nil && p.PredictedBytes >= float64(thresh100) {
			t := p.Date
			days := t.Sub(currentDate).Seconds() / 86400.0
			pred.DateAt100Percent = &t
			pred.DaysUntil100Percent = &days
			break
		}
	}
	return pred, nil
}

func allFiniteNonNeg(vals []float64) bool {
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return true
}

func calcErrors(actual, pred []float64) (mae, rmse, mape float64) {
	n := float64(len(actual))
	var absSum, sqSum, pctSum float64
	var pctCount float64
	for i := range actual {
		diff := actual[i] - pred[i]
		absSum += math.Abs(diff)
		sqSum += diff * diff
		if actual[i] != 0 {
			pctSum += math.Abs(diff/actual[i]) * 100.0
			pctCount++
		}
	}
	mae = absSum / n
	rmse = math.Sqrt(sqSum / n)
	if pctCount > 0 {
		mape = pctSum / pctCount
	}
	return mae, rmse, mape
}

func rootLabel(root string) string {
	if root == "" {
		return "all roots"
	}
	return root
}
