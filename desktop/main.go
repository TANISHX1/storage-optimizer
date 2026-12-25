package main

import (
	"flag"
	"fmt"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

type desktopApp struct {
	fyneApp   fyne.App
	win       fyne.Window
	client    *Client
	sockPath  string
	daemonCmd *exec.Cmd

	mu           sync.Mutex
	dupSelected  map[int64]bool
	staleSelect  map[int64]bool
	dupPage      int
	dupTotalPg   int
	staleDays    int
	stalePage    int
	staleTotalPg int
	selectedRoot string

	statusLabel *widget.Label

	// Dashboard widgets
	dashDiskText  *widget.Label
	dashDiskBar   *widget.ProgressBar
	dashTotalVal  *widget.Label
	dashTotalSub  *widget.Label
	dashDupVal    *widget.Label
	dashDupSub    *widget.Label
	dashStaleVal  *widget.Label
	dashStaleSub  *widget.Label
	dashReclVal   *widget.Label
	dashCatBox    *fyne.Container
	dashRecBox    *fyne.Container

	// Scan widgets
	scanPathEntry *widget.Entry
	scanWorkers   *widget.Slider
	scanWorkerLbl *widget.Label
	scanStartBtn  *widget.Button
	scanProgress  *widget.ProgressBarInfinite
	scanStatusLbl *widget.Label
	snapBox       *fyne.Container

	// Duplicates widgets
	dupSummaryLbl *widget.Label
	dupListBox    *fyne.Container
	dupPageLbl    *widget.Label

	// Stale widgets
	staleSummaryLbl *widget.Label
	staleListBox    *fyne.Container
	stalePageLbl    *widget.Label

	// Forecast widgets
	rootSelect     *widget.Select
	fcModelVal     *widget.Label
	fcGrowthVal    *widget.Label
	fcFullVal      *widget.Label
	fcStatusLbl    *widget.Label
	fcChartBox     *fyne.Container
	fcRecsBox      *fyne.Container

	// Audit widgets
	auditBox *fyne.Container

	tabs *container.AppTabs
}

func main() {
	sockFlag := flag.String("socket", DefaultSocketPath(), "Unix domain socket path for dentry daemon")
	scanFlag := flag.String("scan", "", "Optional directory path to prefill and scan immediately on launch")
	flag.Parse()

	a := app.NewWithID("dev.dentry.optimizer")
	a.Settings().SetTheme(dentryTheme{})
	win := a.NewWindow("Dentry — Storage Optimizer")
	win.Resize(fyne.NewSize(1120, 740))

	d := &desktopApp{
		fyneApp:     a,
		win:         win,
		client:      NewClient(*sockFlag),
		sockPath:    *sockFlag,
		dupSelected: map[int64]bool{},
		staleSelect: map[int64]bool{},
		dupPage:     1,
		dupTotalPg:  1,
		staleDays:   30,
		stalePage:   1,
		staleTotalPg: 1,
	}

	d.ensureDaemon()
	win.SetContent(d.buildUI())

	win.SetOnClosed(func() {
		if d.daemonCmd != nil && d.daemonCmd.Process != nil {
			_ = d.daemonCmd.Process.Signal(os.Interrupt)
		}
	})

	go func() {
		d.refreshAll()
		if *scanFlag != "" {
			fyne.Do(func() {
				d.scanPathEntry.SetText(*scanFlag)
				d.tabs.SelectIndex(1)
				d.triggerScan()
			})
		}
	}()

	win.ShowAndRun()
}

func (d *desktopApp) ensureDaemon() {
	if _, err := d.client.Health(); err == nil {
		return
	}
	bin := findDaemonBinary()
	if bin == "" {
		return
	}
	cmd := exec.Command(bin, "serve", "--socket", d.sockPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return
	}
	d.daemonCmd = cmd

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := d.client.Health(); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func findDaemonBinary() string {
	candidates := []string{
		"go-core/bin/dentry",
		"../go-core/bin/dentry",
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append([]string{
			filepath.Join(dir, "dentry"),
			filepath.Join(dir, "..", "go-core", "bin", "dentry"),
		}, candidates...)
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	if p, err := exec.LookPath("dentry"); err == nil {
		return p
	}
	return ""
}

func (d *desktopApp) buildUI() fyne.CanvasObject {
	title := canvas.NewText("Dentry", color.NRGBA{R: 236, G: 240, B: 246, A: 255})
	title.TextSize = 20
	title.TextStyle = fyne.TextStyle{Bold: true}
	subtitle := widget.NewLabel("Native Linux Storage Optimizer  •  Unix Socket + Go ML")
	subtitle.Importance = widget.LowImportance

	d.statusLabel = widget.NewLabel("Connecting...")
	refreshBtn := widget.NewButtonWithIcon("Refresh", theme.ViewRefreshIcon(), func() {
		go d.refreshAll()
	})
	header := container.NewHBox(
		container.NewVBox(title, subtitle),
		layout.NewSpacer(),
		d.statusLabel,
		refreshBtn,
	)

	d.tabs = container.NewAppTabs(
		container.NewTabItemWithIcon("Dashboard", theme.HomeIcon(), d.buildDashboardTab()),
		container.NewTabItemWithIcon("Scan", theme.SearchIcon(), d.buildScanTab()),
		container.NewTabItemWithIcon("Duplicates", theme.ContentCopyIcon(), d.buildDuplicatesTab()),
		container.NewTabItemWithIcon("Stale Files", theme.HistoryIcon(), d.buildStaleTab()),
		container.NewTabItemWithIcon("Forecast (ML)", theme.StorageIcon(), d.buildForecastTab()),
		container.NewTabItemWithIcon("Trash & Audit", theme.DeleteIcon(), d.buildAuditTab()),
	)
	d.tabs.SetTabLocation(container.TabLocationTop)

	return container.NewBorder(
		container.NewVBox(container.NewPadded(header), widget.NewSeparator()),
		nil, nil, nil,
		container.NewPadded(d.tabs),
	)
}

func metricCard(label string, val *widget.Label, sub *widget.Label, accent color.NRGBA) fyne.CanvasObject {
	val.TextStyle = fyne.TextStyle{Bold: true}
	lbl := widget.NewLabel(label)
	lbl.Importance = widget.LowImportance
	sub.Importance = widget.LowImportance
	bar := canvas.NewRectangle(accent)
	bar.SetMinSize(fyne.NewSize(4, 0))
	bg := canvas.NewRectangle(color.NRGBA{R: 26, G: 29, B: 36, A: 255})
	bg.CornerRadius = 8
	content := container.NewBorder(nil, nil, bar, nil, container.NewPadded(container.NewVBox(lbl, val, sub)))
	return container.NewStack(bg, content)
}

func (d *desktopApp) buildDashboardTab() fyne.CanvasObject {
	d.dashDiskText = widget.NewLabel("Partition usage loading...")
	d.dashDiskBar = widget.NewProgressBar()

	d.dashTotalVal = widget.NewLabel("--")
	d.dashTotalSub = widget.NewLabel("-- files")
	d.dashDupVal = widget.NewLabel("--")
	d.dashDupSub = widget.NewLabel("-- redundant")
	d.dashStaleVal = widget.NewLabel("--")
	d.dashStaleSub = widget.NewLabel("30+ days inactive")
	d.dashReclVal = widget.NewLabel("--")
	reclSub := widget.NewLabel("Duplicates + stale")

	cards := container.NewGridWithColumns(4,
		metricCard("Total Indexed", d.dashTotalVal, d.dashTotalSub, color.NRGBA{R: 48, G: 140, B: 255, A: 255}),
		metricCard("Duplicate Waste", d.dashDupVal, d.dashDupSub, color.NRGBA{R: 255, G: 214, B: 10, A: 255}),
		metricCard("Stale Storage", d.dashStaleVal, d.dashStaleSub, color.NRGBA{R: 255, G: 159, B: 10, A: 255}),
		metricCard("Reclaimable", d.dashReclVal, reclSub, color.NRGBA{R: 48, G: 209, B: 88, A: 255}),
	)

	d.dashCatBox = container.NewVBox(widget.NewLabel("No categories indexed yet."))
	d.dashRecBox = container.NewVBox(widget.NewLabel("No recommendations yet."))

	diskCard := widget.NewCard("Disk Partition (syscall.Statfs)", "", container.NewVBox(d.dashDiskText, d.dashDiskBar))
	catCard := widget.NewCard("Storage Categories", "", d.dashCatBox)
	recCard := widget.NewCard("Top Recommendations", "", d.dashRecBox)

	return container.NewVScroll(container.NewVBox(
		diskCard,
		cards,
		container.NewGridWithColumns(2, catCard, recCard),
	))
}

func (d *desktopApp) buildScanTab() fyne.CanvasObject {
	home, _ := os.UserHomeDir()
	d.scanPathEntry = widget.NewEntry()
	d.scanPathEntry.SetPlaceHolder("/path/to/scan")
	if home != "" {
		d.scanPathEntry.SetText(filepath.Join(home, "Documents"))
	}

	browseBtn := widget.NewButtonWithIcon("Browse...", theme.FolderOpenIcon(), func() {
		dlg := dialog.NewFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil || uri == nil {
				return
			}
			d.scanPathEntry.SetText(uri.Path())
		}, d.win)
		dlg.Show()
	})

	maxW := float64(runtime.NumCPU() * 2)
	if maxW < 4 {
		maxW = 4
	}
	d.scanWorkers = widget.NewSlider(1, maxW)
	d.scanWorkers.Value = float64(runtime.NumCPU())
	d.scanWorkers.Step = 1
	d.scanWorkerLbl = widget.NewLabel(fmt.Sprintf("%d workers", int(d.scanWorkers.Value)))
	d.scanWorkers.OnChanged = func(v float64) {
		d.scanWorkerLbl.SetText(fmt.Sprintf("%d workers", int(v)))
	}

	d.scanStartBtn = widget.NewButtonWithIcon("Start Scan", theme.MediaPlayIcon(), func() {
		d.triggerScan()
	})
	d.scanStartBtn.Importance = widget.HighImportance

	d.scanProgress = widget.NewProgressBarInfinite()
	d.scanProgress.Hide()
	d.scanStatusLbl = widget.NewLabel("Idle")
	d.snapBox = container.NewVBox(widget.NewLabel("No snapshots recorded yet."))

	form := widget.NewCard("Concurrent Filesystem Scanner", "", container.NewVBox(
		widget.NewLabel("Target Directory"),
		container.NewBorder(nil, nil, nil, browseBtn, d.scanPathEntry),
		container.NewHBox(widget.NewLabel("Worker Pool:"), d.scanWorkerLbl),
		d.scanWorkers,
		d.scanStartBtn,
		d.scanProgress,
		d.scanStatusLbl,
	))

	snaps := widget.NewCard("Historical Scan Snapshots", "", d.snapBox)
	return container.NewVScroll(container.NewVBox(form, snaps))
}

func (d *desktopApp) triggerScan() {
	path := strings.TrimSpace(d.scanPathEntry.Text)
	if path == "" {
		dialog.ShowInformation("Missing path", "Enter or select a directory to scan.", d.win)
		return
	}
	workers := int(d.scanWorkers.Value)
	d.scanStartBtn.Disable()
	d.scanProgress.Show()
	d.scanStatusLbl.SetText("Starting scan on " + path + "...")

	go func() {
		if err := d.client.StartScan(path, workers); err != nil {
			fyne.Do(func() {
				d.scanStartBtn.Enable()
				d.scanProgress.Hide()
				d.scanStatusLbl.SetText("Error: " + err.Error())
			})
			return
		}
		for {
			time.Sleep(600 * time.Millisecond)
			st, err := d.client.ScanStatus()
			if err != nil {
				fyne.Do(func() {
					d.scanStartBtn.Enable()
					d.scanProgress.Hide()
					d.scanStatusLbl.SetText("Polling error: " + err.Error())
				})
				return
			}
			if st.Status == "scanning" {
				fyne.Do(func() {
					d.scanStatusLbl.SetText(fmt.Sprintf("Scanning %s — %d files (%s)", st.TargetPath, st.FilesScanned, fmtBytes(st.TotalBytes)))
				})
				continue
			}
			fyne.Do(func() {
				d.scanStartBtn.Enable()
				d.scanProgress.Hide()
				if st.Status == "completed" {
					d.scanStatusLbl.SetText(fmt.Sprintf("Completed: %d files (%s), %d pruned", st.FilesScanned, fmtBytes(st.TotalBytes), st.PrunedRows))
				} else {
					d.scanStatusLbl.SetText("Failed: " + st.Error)
				}
			})
			d.refreshAll()
			return
		}
	}()
}

func (d *desktopApp) buildDuplicatesTab() fyne.CanvasObject {
	d.dupSummaryLbl = widget.NewLabel("0 duplicate groups")
	d.dupListBox = container.NewVBox()
	d.dupPageLbl = widget.NewLabel("1 / 1")

	trashBtn := widget.NewButtonWithIcon("Move to Trash", theme.DeleteIcon(), func() {
		d.confirmAction(d.dupSelected, "trash")
	})
	trashBtn.Importance = widget.WarningImportance
	permBtn := widget.NewButton("Delete Permanently", func() {
		d.confirmAction(d.dupSelected, "permanent")
	})
	permBtn.Importance = widget.DangerImportance

	prevBtn := widget.NewButton("Prev", func() {
		if d.dupPage > 1 {
			d.dupPage--
			go d.loadDuplicates()
		}
	})
	nextBtn := widget.NewButton("Next", func() {
		if d.dupPage < d.dupTotalPg {
			d.dupPage++
			go d.loadDuplicates()
		}
	})

	top := container.NewHBox(d.dupSummaryLbl, layout.NewSpacer(), trashBtn, permBtn)
	bottom := container.NewHBox(layout.NewSpacer(), prevBtn, d.dupPageLbl, nextBtn, layout.NewSpacer())
	return container.NewBorder(top, bottom, nil, nil, container.NewVScroll(d.dupListBox))
}

func (d *desktopApp) buildStaleTab() fyne.CanvasObject {
	d.staleSummaryLbl = widget.NewLabel("0 stale files")
	d.staleListBox = container.NewVBox()
	d.stalePageLbl = widget.NewLabel("1 / 1")

	dayButtons := container.NewHBox()
	for _, days := range []int{30, 60, 90, 180, 365} {
		dd := days
		dayButtons.Add(widget.NewButton(fmt.Sprintf("%dd", dd), func() {
			d.staleDays = dd
			d.stalePage = 1
			go d.loadStale()
		}))
	}

	trashBtn := widget.NewButtonWithIcon("Trash Selected", theme.DeleteIcon(), func() {
		d.confirmAction(d.staleSelect, "trash")
	})
	trashBtn.Importance = widget.WarningImportance
	permBtn := widget.NewButton("Delete Permanently", func() {
		d.confirmAction(d.staleSelect, "permanent")
	})
	permBtn.Importance = widget.DangerImportance

	prevBtn := widget.NewButton("Prev", func() {
		if d.stalePage > 1 {
			d.stalePage--
			go d.loadStale()
		}
	})
	nextBtn := widget.NewButton("Next", func() {
		if d.stalePage < d.staleTotalPg {
			d.stalePage++
			go d.loadStale()
		}
	})

	top := container.NewVBox(
		container.NewHBox(widget.NewLabel("Inactive for:"), dayButtons, layout.NewSpacer(), trashBtn, permBtn),
		d.staleSummaryLbl,
	)
	bottom := container.NewHBox(layout.NewSpacer(), prevBtn, d.stalePageLbl, nextBtn, layout.NewSpacer())
	return container.NewBorder(top, bottom, nil, nil, container.NewVScroll(d.staleListBox))
}

func (d *desktopApp) buildForecastTab() fyne.CanvasObject {
	d.rootSelect = widget.NewSelect([]string{}, func(selected string) {
		if selected != d.selectedRoot {
			d.selectedRoot = selected
			go d.loadAnalysis()
		}
	})
	d.fcModelVal = widget.NewLabel("--")
	d.fcGrowthVal = widget.NewLabel("--")
	d.fcFullVal = widget.NewLabel("--")
	d.fcStatusLbl = widget.NewLabel("Waiting for snapshots...")
	d.fcChartBox = container.NewStack()
	d.fcRecsBox = container.NewVBox()

	cards := container.NewGridWithColumns(3,
		metricCard("Selected Model", d.fcModelVal, d.fcStatusLbl, color.NRGBA{R: 191, G: 90, B: 242, A: 255}),
		metricCard("Daily Growth", d.fcGrowthVal, widget.NewLabel("Pure Go ML"), color.NRGBA{R: 100, G: 210, B: 255, A: 255}),
		metricCard("Days Until Full", d.fcFullVal, widget.NewLabel("Based on statfs"), color.NRGBA{R: 255, G: 159, B: 10, A: 255}),
	)

	chartCard := widget.NewCard("Historical Usage + 30-Day Go ML Forecast", "", d.fcChartBox)
	recsCard := widget.NewCard("Recommendations", "", d.fcRecsBox)

	return container.NewVScroll(container.NewVBox(
		container.NewHBox(widget.NewLabel("Indexed Root:"), d.rootSelect),
		cards,
		chartCard,
		recsCard,
	))
}

func (d *desktopApp) buildAuditTab() fyne.CanvasObject {
	d.auditBox = container.NewVBox(widget.NewLabel("No cleanup actions recorded yet."))
	return container.NewVScroll(widget.NewCard("FreeDesktop XDG Trash & Immutable Audit Log", "", d.auditBox))
}

func (d *desktopApp) confirmAction(sel map[int64]bool, mode string) {
	d.mu.Lock()
	ids := make([]int64, 0, len(sel))
	for id, on := range sel {
		if on {
			ids = append(ids, id)
		}
	}
	d.mu.Unlock()
	if len(ids) == 0 {
		dialog.ShowInformation("No selection", "Select at least one file first.", d.win)
		return
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	title := "Move to XDG Trash"
	msg := fmt.Sprintf("Move %d selected file(s) to FreeDesktop Trash?", len(ids))
	if mode == "permanent" {
		title = "Permanently Delete Files"
		msg = fmt.Sprintf("PERMANENTLY delete %d file(s)? This cannot be undone.", len(ids))
	}
	dialog.ShowConfirm(title, msg, func(ok bool) {
		if !ok {
			return
		}
		go func() {
			resp, err := d.client.ExecuteAction(ids, mode)
			fyne.Do(func() {
				if err != nil {
					dialog.ShowError(err, d.win)
					return
				}
				d.mu.Lock()
				for _, id := range ids {
					delete(sel, id)
				}
				d.mu.Unlock()
				dialog.ShowInformation("Done", fmt.Sprintf("Processed %d file(s), freed %s.", resp.ProcessedCount, fmtBytes(resp.FreedBytes)), d.win)
			})
			d.refreshAll()
		}()
	}, d.win)
}

func (d *desktopApp) refreshAll() {
	health, err := d.client.Health()
	if err != nil {
		fyne.Do(func() {
			d.statusLabel.SetText("Daemon offline (" + filepath.Base(d.sockPath) + ")")
		})
		return
	}
	fyne.Do(func() {
		d.statusLabel.SetText(fmt.Sprintf("Connected (UDS v%s)", health.Version))
	})

	d.loadRoots()
	d.loadAnalysis()
	d.loadDuplicates()
	d.loadStale()
	d.loadSnapshots()
	d.loadAudit()
}

func (d *desktopApp) loadRoots() {
	roots, err := d.client.Roots()
	if err != nil {
		return
	}
	fyne.Do(func() {
		d.rootSelect.SetOptions(roots)
		if d.selectedRoot == "" && len(roots) > 0 {
			d.selectedRoot = roots[len(roots)-1]
			d.rootSelect.SetSelected(d.selectedRoot)
		}
	})
}

func (d *desktopApp) loadAnalysis() {
	rep, err := d.client.Analysis(d.selectedRoot, 30)
	if err != nil {
		return
	}
	snaps, _ := d.client.Snapshots(rep.Root, 30)

	fyne.Do(func() {
		if rep.Disk != nil {
			d.dashDiskText.SetText(fmt.Sprintf("%s — %.1f%% used (%s / %s)", rep.Disk.Path, rep.Disk.UsedPercent, fmtBytes(int64(rep.Disk.UsedBytes)), fmtBytes(int64(rep.Disk.TotalBytes))))
			d.dashDiskBar.SetValue(rep.Disk.UsedPercent / 100.0)
		}
		if rep.Stats != nil {
			d.dashTotalVal.SetText(fmtBytes(rep.Stats.TotalBytes))
			d.dashTotalSub.SetText(fmt.Sprintf("%d files indexed", rep.Stats.TotalFiles))
			d.dashDupVal.SetText(fmtBytes(rep.Stats.TotalWastedBytes))
			d.dashDupSub.SetText(fmt.Sprintf("%d groups (%d files)", rep.Stats.TotalDuplicates, rep.Stats.TotalDuplicateFiles))
			d.dashStaleVal.SetText(fmtBytes(rep.Stats.TotalStaleBytes))
			d.dashStaleSub.SetText(fmt.Sprintf("%d files (30+ days)", rep.Stats.TotalStaleFiles))
			d.dashReclVal.SetText(fmtBytes(rep.Stats.TotalWastedBytes + rep.Stats.TotalStaleBytes))

			d.dashCatBox.RemoveAll()
			if len(rep.Stats.Categories) == 0 {
				d.dashCatBox.Add(widget.NewLabel("No categories yet."))
			}
			for _, c := range rep.Stats.Categories {
				frac := 0.0
				if rep.Stats.TotalBytes > 0 {
					frac = float64(c.TotalBytes) / float64(rep.Stats.TotalBytes)
				}
				pb := widget.NewProgressBar()
				pb.SetValue(frac)
				d.dashCatBox.Add(container.NewVBox(
					widget.NewLabel(fmt.Sprintf("%s — %s (%d files)", c.Category, fmtBytes(c.TotalBytes), c.TotalFiles)),
					pb,
				))
			}
			d.dashCatBox.Refresh()
		}

		// Recommendations (Dashboard + Forecast)
		renderRecs := func(box *fyne.Container) {
			box.RemoveAll()
			if len(rep.Recommendations) == 0 {
				box.Add(widget.NewLabel("No active cleanup warnings."))
			}
			for _, r := range rep.Recommendations {
				lbl := widget.NewLabel(fmt.Sprintf("[%s] %s\n%s", strings.ToUpper(r.Severity), r.Title, r.Message))
				lbl.Wrapping = fyne.TextWrapWord
				box.Add(lbl)
				box.Add(widget.NewSeparator())
			}
			box.Refresh()
		}
		renderRecs(d.dashRecBox)
		renderRecs(d.fcRecsBox)

		// Forecast cards & chart
		fc := rep.Forecast
		if fc.Status == "ready" {
			d.fcModelVal.SetText(fc.Model)
			d.fcGrowthVal.SetText(fmtBytes(int64(fc.DailyGrowthBytes)) + "/day")
			d.fcStatusLbl.SetText(fmt.Sprintf("MAE %s • MAPE %.1f%%", fmtBytes(int64(fc.MAEBytes)), fc.MAPEPercent))
		} else {
			d.fcModelVal.SetText("Warming Up")
			d.fcGrowthVal.SetText("--")
			d.fcStatusLbl.SetText(fc.Message)
		}
		if rep.Capacity != nil && rep.Capacity.DaysUntil100Percent != nil {
			d.fcFullVal.SetText(fmt.Sprintf("%.0f days", *rep.Capacity.DaysUntil100Percent))
		} else {
			d.fcFullVal.SetText("> 30d / N/A")
		}

		d.fcChartBox.RemoveAll()
		d.fcChartBox.Add(buildForecastChart(snaps, fc.ForecastPoints))
		d.fcChartBox.Refresh()
	})
}

func buildForecastChart(history []ScanSnapshot, forecast []ForecastPoint) fyne.CanvasObject {
	const width, height, pad = float32(760), float32(200), float32(20)
	bg := canvas.NewRectangle(color.NRGBA{R: 20, G: 23, B: 29, A: 255})
	bg.CornerRadius = 6
	bg.Resize(fyne.NewSize(width, height))
	bg.Move(fyne.NewPos(0, 0))
	bg.SetMinSize(fyne.NewSize(width, height))

	if len(history) == 0 && len(forecast) == 0 {
		return container.NewStack(bg, container.NewCenter(widget.NewLabel("Run multiple scans on the same directory to render a growth chart.")))
	}

	type pt struct {
		val        float64
		isForecast bool
	}
	var pts []pt
	for _, s := range history {
		pts = append(pts, pt{val: float64(s.TotalBytes), isForecast: false})
	}
	for _, p := range forecast {
		pts = append(pts, pt{val: p.PredictedBytes, isForecast: true})
	}

	minV, maxV := pts[0].val, pts[0].val
	for _, p := range pts {
		if p.val < minV {
			minV = p.val
		}
		if p.val > maxV {
			maxV = p.val
		}
	}
	if maxV <= minV {
		maxV = minV + 1
	}

	objects := []fyne.CanvasObject{bg}
	n := len(pts)
	toXY := func(i int, v float64) (float32, float32) {
		x := pad
		if n > 1 {
			x = pad + (float32(i)/float32(n-1))*(width-2*pad)
		}
		yNorm := float32((v - minV) / (maxV - minV))
		y := height - pad - yNorm*(height-2*pad)
		return x, y
	}

	for i := 1; i < n; i++ {
		x1, y1 := toXY(i-1, pts[i-1].val)
		x2, y2 := toXY(i, pts[i].val)
		col := color.NRGBA{R: 100, G: 210, B: 255, A: 255}
		if pts[i].isForecast {
			col = color.NRGBA{R: 191, G: 90, B: 242, A: 255}
		}
		line := canvas.NewLine(col)
		line.StrokeWidth = 2.5
		line.Position1 = fyne.NewPos(x1, y1)
		line.Position2 = fyne.NewPos(x2, y2)
		objects = append(objects, line)
	}
	canvasArea := container.NewStack(bg, container.NewWithoutLayout(objects[1:]...))
	legend := widget.NewLabel(fmt.Sprintf("Range: %s  →  %s   (Blue: History, Purple: Go ML Forecast)", fmtBytes(int64(minV)), fmtBytes(int64(maxV))))
	legend.Importance = widget.LowImportance
	return container.NewVBox(canvasArea, legend)
}

func (d *desktopApp) loadDuplicates() {
	rep, err := d.client.Duplicates(d.dupPage, 20)
	if err != nil {
		return
	}
	d.dupTotalPg = rep.TotalPages
	if d.dupTotalPg < 1 {
		d.dupTotalPg = 1
	}

	fyne.Do(func() {
		d.dupSummaryLbl.SetText(fmt.Sprintf("%d groups  •  %d files  •  %s wasted", rep.TotalGroups, rep.TotalDuplicateFiles, fmtBytes(rep.TotalWastedBytes)))
		d.dupPageLbl.SetText(fmt.Sprintf("%d / %d", d.dupPage, d.dupTotalPg))
		d.dupListBox.RemoveAll()
		if len(rep.Groups) == 0 {
			d.dupListBox.Add(widget.NewLabel("No duplicate files found."))
			d.dupListBox.Refresh()
			return
		}
		for _, g := range rep.Groups {
			short := g.ContentHash
			if len(short) > 12 {
				short = short[:12] + "..."
			}
			header := fmt.Sprintf("SHA-256 %s  •  %d copies  •  %s wasted", short, g.DuplicateCount, fmtBytes(g.WastedBytes))
			rows := container.NewVBox()
			for idx, f := range g.Files {
				file := f
				tag := "Duplicate"
				if file.IsHardlink {
					tag = "Hardlink (0 B)"
				} else if idx == 0 {
					tag = "Original (keep)"
				}
				cb := widget.NewCheck(fmt.Sprintf("[%s] %s (%s)", tag, file.Path, fmtBytes(file.Size)), func(on bool) {
					d.mu.Lock()
					if on {
						d.dupSelected[file.ID] = true
					} else {
						delete(d.dupSelected, file.ID)
					}
					d.mu.Unlock()
				})
				d.mu.Lock()
				cb.Checked = d.dupSelected[file.ID]
				d.mu.Unlock()
				if file.Category == "system_protected" {
					cb.Disable()
				}
				rows.Add(cb)
			}
			d.dupListBox.Add(widget.NewCard(header, "", rows))
		}
		d.dupListBox.Refresh()
	})
}

func (d *desktopApp) loadStale() {
	rep, err := d.client.Stale(d.staleDays, d.stalePage, 40)
	if err != nil {
		return
	}
	d.staleTotalPg = rep.TotalPages
	if d.staleTotalPg < 1 {
		d.staleTotalPg = 1
	}

	fyne.Do(func() {
		d.staleSummaryLbl.SetText(fmt.Sprintf("%d stale files (%d+ days)  •  %s", rep.TotalFiles, d.staleDays, fmtBytes(rep.TotalBytes)))
		d.stalePageLbl.SetText(fmt.Sprintf("%d / %d", d.stalePage, d.staleTotalPg))
		d.staleListBox.RemoveAll()
		if len(rep.Files) == 0 {
			d.staleListBox.Add(widget.NewLabel("No stale files matching threshold."))
			d.staleListBox.Refresh()
			return
		}
		for _, f := range rep.Files {
			file := f
			cb := widget.NewCheck(fmt.Sprintf("[%.2f | %s] %s (%s)", file.StalenessScore, file.Category, file.Path, fmtBytes(file.Size)), func(on bool) {
				d.mu.Lock()
				if on {
					d.staleSelect[file.ID] = true
				} else {
					delete(d.staleSelect, file.ID)
				}
				d.mu.Unlock()
			})
			d.mu.Lock()
			cb.Checked = d.staleSelect[file.ID]
			d.mu.Unlock()
			if file.Category == "system_protected" {
				cb.Disable()
			}
			d.staleListBox.Add(cb)
		}
		d.staleListBox.Refresh()
	})
}

func (d *desktopApp) loadSnapshots() {
	snaps, err := d.client.Snapshots("", 20)
	if err != nil {
		return
	}
	fyne.Do(func() {
		d.snapBox.RemoveAll()
		if len(snaps) == 0 {
			d.snapBox.Add(widget.NewLabel("No snapshots recorded yet."))
			d.snapBox.Refresh()
			return
		}
		for i := len(snaps) - 1; i >= 0; i-- {
			s := snaps[i]
			d.snapBox.Add(widget.NewLabel(fmt.Sprintf("#%d  %s  •  %s  •  %d files  (%s)", s.ID, s.ScannedAt.Format("2006-01-02 15:04"), s.RootPath, s.TotalFiles, fmtBytes(s.TotalBytes))))
		}
		d.snapBox.Refresh()
	})
}

func (d *desktopApp) loadAudit() {
	logs, err := d.client.ActionHistory(50)
	if err != nil {
		return
	}
	fyne.Do(func() {
		d.auditBox.RemoveAll()
		if len(logs) == 0 {
			d.auditBox.Add(widget.NewLabel("No cleanup actions logged yet."))
			d.auditBox.Refresh()
			return
		}
		for _, l := range logs {
			entry := l
			row := container.NewBorder(
				nil, nil, nil,
				func() fyne.CanvasObject {
					if entry.ActionMode == "trash" && entry.Status != "restored" {
						return widget.NewButton("Restore", func() {
							go func() {
								if err := d.client.RestoreAction(entry.ID); err != nil {
									fyne.Do(func() { dialog.ShowError(err, d.win) })
									return
								}
								d.refreshAll()
							}()
						})
					}
					lbl := widget.NewLabel(strings.ToUpper(entry.Status))
					lbl.Importance = widget.LowImportance
					return lbl
				}(),
				widget.NewLabel(fmt.Sprintf("#%d [%s] %s (%s) — %s", entry.ID, strings.ToUpper(entry.ActionMode), entry.FilePath, fmtBytes(entry.FileSize), entry.PerformedAt.Format("2006-01-02 15:04"))),
			)
			d.auditBox.Add(row)
			d.auditBox.Add(widget.NewSeparator())
		}
		d.auditBox.Refresh()
	})
}

func fmtBytes(b int64) string {
	if b < 1024 {
		return fmt.Sprintf("%d B", b)
	}
	const unit = 1024
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
