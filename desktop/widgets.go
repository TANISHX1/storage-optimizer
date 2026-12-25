package main

import (
	"fmt"
	"image/color"
	"math"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"
)

// --- Styled Surface Panel (clean native card with subtle 1px border) ---

func makeCard(content fyne.CanvasObject) fyne.CanvasObject {
	bg := canvas.NewRectangle(colCardBg)
	bg.FillColor = colCardBg
	bg.StrokeColor = colBorder
	bg.StrokeWidth = 1
	bg.CornerRadius = 10
	return container.NewStack(bg, container.NewPadded(content))
}

func makeTitledCard(title string, subtitle string, body fyne.CanvasObject) fyne.CanvasObject {
	titleTxt := canvas.NewText(title, colTextPrimary)
	titleTxt.TextSize = 14
	titleTxt.TextStyle = fyne.TextStyle{Bold: true}

	head := container.NewVBox(titleTxt)
	if subtitle != "" {
		subTxt := canvas.NewText(subtitle, colTextSecondary)
		subTxt.TextSize = 12
		head.Add(subTxt)
	}
	return makeCard(container.NewVBox(head, body))
}

// --- KPI Metric Card (clean, uniform, high-contrast typography) ---

type kpiCard struct {
	root *fyne.Container
	val  *canvas.Text
	sub  *canvas.Text
}

func newKPICard(label string, valueColor color.Color) *kpiCard {
	lbl := canvas.NewText(label, colTextSecondary)
	lbl.TextSize = 12
	lbl.TextStyle = fyne.TextStyle{Bold: false}

	val := canvas.NewText("—", valueColor)
	val.TextSize = 22
	val.TextStyle = fyne.TextStyle{Bold: true}

	sub := canvas.NewText(" ", colTextMuted)
	sub.TextSize = 11.5

	inner := container.NewVBox(lbl, val, sub)
	bg := canvas.NewRectangle(colCardBg)
	bg.StrokeColor = colBorder
	bg.StrokeWidth = 1
	bg.CornerRadius = 10

	return &kpiCard{
		root: container.NewStack(bg, container.NewPadded(inner)),
		val:  val,
		sub:  sub,
	}
}

func (k *kpiCard) set(value string, footnote string) {
	k.val.Text = value
	k.val.Refresh()
	k.sub.Text = footnote
	k.sub.Refresh()
}

// --- Horizontal Segmented Storage Bar (clean OS Disk Utility look) ---

type barSegment struct {
	label string
	value float64
	color color.NRGBA
}

type segmentedBar struct {
	widget.BaseWidget
	segments []barSegment
	total    float64
}

func newSegmentedBar() *segmentedBar {
	b := &segmentedBar{}
	b.ExtendBaseWidget(b)
	return b
}

func (b *segmentedBar) SetData(total float64, segs []barSegment) {
	b.total = total
	b.segments = segs
	b.Refresh()
}

func (b *segmentedBar) MinSize() fyne.Size {
	return fyne.NewSize(160, 12)
}

func (b *segmentedBar) CreateRenderer() fyne.WidgetRenderer {
	track := canvas.NewRectangle(colTrackEmpty)
	track.CornerRadius = 6
	return &segmentedBarRenderer{bar: b, track: track}
}

type segmentedBarRenderer struct {
	bar   *segmentedBar
	track *canvas.Rectangle
	rects []*canvas.Rectangle
}

func (r *segmentedBarRenderer) Layout(size fyne.Size) {
	r.track.Resize(size)
	r.track.Move(fyne.NewPos(0, 0))

	// Ensure rect count matches segments
	for len(r.rects) < len(r.bar.segments) {
		rect := canvas.NewRectangle(colTrackEmpty)
		rect.CornerRadius = 3
		r.rects = append(r.rects, rect)
	}

	if r.bar.total <= 0 || len(r.bar.segments) == 0 {
		for _, rc := range r.rects {
			rc.Hide()
		}
		return
	}

	var x float32
	for i, seg := range r.bar.segments {
		rc := r.rects[i]
		if seg.value <= 0 {
			rc.Hide()
			continue
		}
		frac := float32(seg.value / r.bar.total)
		w := frac * size.Width
		if x+w > size.Width {
			w = size.Width - x
		}
		if w < 3 && seg.value > 0 {
			w = 3
		}
		if x >= size.Width || w <= 0 {
			rc.Hide()
			continue
		}
		rc.FillColor = seg.color
		rc.Move(fyne.NewPos(x, 0))
		rc.Resize(fyne.NewSize(w, size.Height))
		rc.Show()
		x += w
		if i < len(r.bar.segments)-1 {
			x += 1.5 // subtle breathing gap between segments
		}
	}
	for i := len(r.bar.segments); i < len(r.rects); i++ {
		r.rects[i].Hide()
	}
}

func (r *segmentedBarRenderer) MinSize() fyne.Size {
	return fyne.NewSize(160, 12)
}

func (r *segmentedBarRenderer) Refresh() {
	r.track.FillColor = colTrackEmpty
	r.track.Refresh()
	r.Layout(r.bar.Size())
	for _, rc := range r.rects {
		rc.Refresh()
	}
}

func (r *segmentedBarRenderer) Objects() []fyne.CanvasObject {
	objs := make([]fyne.CanvasObject, 0, len(r.rects)+1)
	objs = append(objs, r.track)
	for _, rc := range r.rects {
		objs = append(objs, rc)
	}
	return objs
}

func (r *segmentedBarRenderer) Destroy() {}

func makeLegendItem(dotColor color.NRGBA, name string, val string) fyne.CanvasObject {
	dot := canvas.NewCircle(dotColor)
	dot.Resize(fyne.NewSize(9, 9))
	dotWrap := container.NewCenter(dot)
	dotWrap.Resize(fyne.NewSize(10, 10))
	dotRect := canvas.NewRectangle(dotColor)
	dotRect.CornerRadius = 5
	dotRect.SetMinSize(fyne.NewSize(9, 9))

	nameTxt := canvas.NewText(name, colTextSecondary)
	nameTxt.TextSize = 12
	valTxt := canvas.NewText(val, colTextPrimary)
	valTxt.TextSize = 12
	valTxt.TextStyle = fyne.TextStyle{Bold: true}
	return container.NewHBox(container.NewCenter(dotRect), nameTxt, valTxt)
}

// --- Native Sidebar Navigation Item (hover + active + optional count badge) ---

type navItem struct {
	widget.BaseWidget
	label    string
	icon     fyne.Resource
	badge    string
	active   bool
	hovered  bool
	onTapped func()
}

func newNavItem(label string, icon fyne.Resource, onTapped func()) *navItem {
	n := &navItem{
		label:    label,
		icon:     icon,
		onTapped: onTapped,
	}
	n.ExtendBaseWidget(n)
	return n
}

func (n *navItem) SetActive(active bool) {
	if n.active == active {
		return
	}
	n.active = active
	n.Refresh()
}

func (n *navItem) SetBadge(text string) {
	if n.badge == text {
		return
	}
	n.badge = text
	n.Refresh()
}

func (n *navItem) Tapped(*fyne.PointEvent) {
	if n.onTapped != nil {
		n.onTapped()
	}
}

func (n *navItem) MouseIn(*desktop.MouseEvent) {
	n.hovered = true
	n.Refresh()
}

func (n *navItem) MouseMoved(*desktop.MouseEvent) {}

func (n *navItem) MouseOut() {
	n.hovered = false
	n.Refresh()
}

func (n *navItem) Cursor() desktop.Cursor {
	return desktop.PointerCursor
}

func (n *navItem) CreateRenderer() fyne.WidgetRenderer {
	bg := canvas.NewRectangle(color.Transparent)
	bg.CornerRadius = 7

	indicator := canvas.NewRectangle(colAccent)
	indicator.CornerRadius = 2
	indicator.SetMinSize(fyne.NewSize(3, 16))
	indicator.Hide()

	icon := widget.NewIcon(n.icon)
	text := canvas.NewText(n.label, colTextSecondary)
	text.TextSize = 13

	badgeBg := canvas.NewRectangle(color.NRGBA{R: 0x3b, G: 0x3b, B: 0x3b, A: 0xff})
	badgeBg.CornerRadius = 8
	badgeTxt := canvas.NewText("", colTextSecondary)
	badgeTxt.TextSize = 10.5
	badgeTxt.TextStyle = fyne.TextStyle{Bold: true}
	badgeWrap := container.NewStack(badgeBg, container.NewCenter(badgeTxt))
	badgeWrap.Hide()

	row := container.NewHBox(
		container.NewCenter(indicator),
		container.NewCenter(icon),
		text,
		layout.NewSpacer(),
		container.NewCenter(badgeWrap),
	)
	content := container.NewStack(bg, container.NewPadded(row))

	return &navItemRenderer{
		item:      n,
		bg:        bg,
		indicator: indicator,
		icon:      icon,
		text:      text,
		badgeBg:   badgeBg,
		badgeTxt:  badgeTxt,
		badgeWrap: badgeWrap,
		content:   content,
	}
}

type navItemRenderer struct {
	item      *navItem
	bg        *canvas.Rectangle
	indicator *canvas.Rectangle
	icon      *widget.Icon
	text      *canvas.Text
	badgeBg   *canvas.Rectangle
	badgeTxt  *canvas.Text
	badgeWrap *fyne.Container
	content   *fyne.Container
}

func (r *navItemRenderer) Layout(size fyne.Size) {
	r.content.Resize(size)
	r.content.Move(fyne.NewPos(0, 0))
}

func (r *navItemRenderer) MinSize() fyne.Size {
	return fyne.NewSize(180, 34)
}

func (r *navItemRenderer) Refresh() {
	switch {
	case r.item.active:
		r.bg.FillColor = colCardHover
		r.text.Color = colTextPrimary
		r.text.TextStyle = fyne.TextStyle{Bold: true}
		r.indicator.Show()
	case r.item.hovered:
		r.bg.FillColor = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0x0d}
		r.text.Color = colTextPrimary
		r.text.TextStyle = fyne.TextStyle{}
		r.indicator.Hide()
	default:
		r.bg.FillColor = color.Transparent
		r.text.Color = colTextSecondary
		r.text.TextStyle = fyne.TextStyle{}
		r.indicator.Hide()
	}
	if r.item.badge != "" && r.item.badge != "0" {
		r.badgeTxt.Text = r.item.badge
		if r.item.active {
			r.badgeBg.FillColor = colAccentSoft
			r.badgeTxt.Color = colTextPrimary
		} else {
			r.badgeBg.FillColor = color.NRGBA{R: 0x3b, G: 0x3b, B: 0x3b, A: 0xff}
			r.badgeTxt.Color = colTextSecondary
		}
		r.badgeWrap.Show()
	} else {
		r.badgeWrap.Hide()
	}
	r.bg.Refresh()
	r.indicator.Refresh()
	r.text.Refresh()
	r.badgeBg.Refresh()
	r.badgeTxt.Refresh()
}

func (r *navItemRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.content}
}

func (r *navItemRenderer) Destroy() {}

// --- Responsive Forecast Line Chart Widget ---

type forecastChart struct {
	widget.BaseWidget
	history  []ScanSnapshot
	forecast []ForecastPoint
}

func newForecastChart() *forecastChart {
	c := &forecastChart{}
	c.ExtendBaseWidget(c)
	return c
}

func (c *forecastChart) SetData(history []ScanSnapshot, forecast []ForecastPoint) {
	c.history = history
	c.forecast = forecast
	c.Refresh()
}

func (c *forecastChart) MinSize() fyne.Size {
	return fyne.NewSize(420, 220)
}

func (c *forecastChart) CreateRenderer() fyne.WidgetRenderer {
	bg := canvas.NewRectangle(colInputBg)
	bg.CornerRadius = 8
	bg.StrokeColor = colBorder
	bg.StrokeWidth = 1

	empty := canvas.NewText("Run multiple scans on the same directory to plot growth history and forecast.", colTextSecondary)
	empty.TextSize = 12.5
	empty.Alignment = fyne.TextAlignCenter

	return &forecastChartRenderer{
		chart: c,
		bg:    bg,
		empty: empty,
	}
}

type forecastChartRenderer struct {
	chart   *forecastChart
	bg      *canvas.Rectangle
	empty   *canvas.Text
	dynamic []fyne.CanvasObject
}

func (r *forecastChartRenderer) rebuild(size fyne.Size) {
	r.dynamic = r.dynamic[:0]
	r.bg.Move(fyne.NewPos(0, 0))
	r.bg.Resize(size)

	type pt struct {
		val        float64
		dateLabel  string
		isForecast bool
	}
	pts := make([]pt, 0, len(r.chart.history)+len(r.chart.forecast))
	for _, s := range r.chart.history {
		pts = append(pts, pt{val: float64(s.TotalBytes), dateLabel: s.ScannedAt.Format("Jan 2")})
	}
	for _, p := range r.chart.forecast {
		pts = append(pts, pt{val: p.PredictedBytes, dateLabel: p.Date.Format("Jan 2"), isForecast: true})
	}

	if len(pts) < 2 || size.Width < 180 || size.Height < 100 {
		r.empty.Show()
		r.empty.Move(fyne.NewPos(0, size.Height/2-8))
		r.empty.Resize(fyne.NewSize(size.Width, 20))
		return
	}
	r.empty.Hide()

	minV, maxV := pts[0].val, pts[0].val
	for _, p := range pts {
		if p.val < minV {
			minV = p.val
		}
		if p.val > maxV {
			maxV = p.val
		}
	}
	padRange := (maxV - minV) * 0.12
	if padRange == 0 {
		padRange = math.Max(1024, maxV*0.1)
	}
	minV = math.Max(0, minV-padRange)
	maxV += padRange

	const (
		leftPad   = float32(76)
		rightPad  = float32(20)
		topPad    = float32(18)
		bottomPad = float32(30)
	)
	plotW := size.Width - leftPad - rightPad
	plotH := size.Height - topPad - bottomPad

	// Gridlines & Y-axis labels (4 ticks)
	for i := 0; i <= 3; i++ {
		frac := float32(i) / 3.0
		y := topPad + (1-frac)*plotH
		val := minV + float64(frac)*(maxV-minV)

		grid := canvas.NewLine(colGridLine)
		grid.StrokeWidth = 1
		grid.Position1 = fyne.NewPos(leftPad, y)
		grid.Position2 = fyne.NewPos(size.Width-rightPad, y)
		r.dynamic = append(r.dynamic, grid)

		lbl := canvas.NewText(fmtBytes(int64(val)), colTextMuted)
		lbl.TextSize = 10.5
		lbl.Alignment = fyne.TextAlignTrailing
		lbl.Move(fyne.NewPos(6, y-7))
		lbl.Resize(fyne.NewSize(leftPad-12, 14))
		r.dynamic = append(r.dynamic, lbl)
	}

	toXY := func(i int, v float64) (float32, float32) {
		x := leftPad + (float32(i)/float32(len(pts)-1))*plotW
		yNorm := float32((v - minV) / (maxV - minV))
		y := topPad + (1-yNorm)*plotH
		return x, y
	}

	// Connecting lines (calm slate blue for history, muted violet for forecast)
	for i := 1; i < len(pts); i++ {
		x1, y1 := toXY(i-1, pts[i-1].val)
		x2, y2 := toXY(i, pts[i].val)
		col := colAccent
		if pts[i].isForecast {
			col = colDuplicate
		}
		line := canvas.NewLine(col)
		line.StrokeWidth = 2.2
		line.Position1 = fyne.NewPos(x1, y1)
		line.Position2 = fyne.NewPos(x2, y2)
		r.dynamic = append(r.dynamic, line)
	}

	// X-axis date ticks (start, middle, end)
	ticks := []int{0, len(pts) / 2, len(pts) - 1}
	seen := map[int]bool{}
	for _, idx := range ticks {
		if seen[idx] {
			continue
		}
		seen[idx] = true
		x, _ := toXY(idx, pts[idx].val)
		lbl := canvas.NewText(pts[idx].dateLabel, colTextMuted)
		lbl.TextSize = 10.5
		lbl.Alignment = fyne.TextAlignCenter
		lbl.Move(fyne.NewPos(x-28, size.Height-bottomPad+7))
		lbl.Resize(fyne.NewSize(56, 14))
		r.dynamic = append(r.dynamic, lbl)
	}

	// Subtle legend in top-left corner of plot
	leg := canvas.NewText(fmt.Sprintf("Blue: History   •   Violet: ML Forecast"), colTextSecondary)
	leg.TextSize = 10.5
	leg.Move(fyne.NewPos(leftPad+4, 3))
	r.dynamic = append(r.dynamic, leg)
}

func (r *forecastChartRenderer) Layout(size fyne.Size) {
	r.rebuild(size)
}

func (r *forecastChartRenderer) MinSize() fyne.Size {
	return r.chart.MinSize()
}

func (r *forecastChartRenderer) Refresh() {
	r.rebuild(r.chart.Size())
	r.bg.Refresh()
	r.empty.Refresh()
	for _, obj := range r.dynamic {
		obj.Refresh()
	}
}

func (r *forecastChartRenderer) Objects() []fyne.CanvasObject {
	objs := make([]fyne.CanvasObject, 0, len(r.dynamic)+2)
	objs = append(objs, r.bg, r.empty)
	objs = append(objs, r.dynamic...)
	return objs
}

func (r *forecastChartRenderer) Destroy() {}

// --- Small Badge / Pill Helper ---

func makePill(text string, textColor color.NRGBA, bgColor color.NRGBA) fyne.CanvasObject {
	bg := canvas.NewRectangle(bgColor)
	bg.CornerRadius = 5
	t := canvas.NewText(text, textColor)
	t.TextSize = 10.5
	t.TextStyle = fyne.TextStyle{Bold: true}
	return container.NewStack(bg, container.NewPadded(t))
}

func sectionLabel(text string) fyne.CanvasObject {
	lbl := canvas.NewText(text, colTextMuted)
	lbl.TextSize = 10.5
	lbl.TextStyle = fyne.TextStyle{Bold: true}
	return container.NewPadded(lbl)
}
