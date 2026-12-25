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

type pageMeta struct {
	key      string
	title    string
	subtitle string
}

var appPages = []pageMeta{
	{"dashboard", "Dashboard", "Disk usage, reclaimable space, and storage overview"},
	{"scan", "Scan & Index", "Index directories and record historical snapshots"},
	{"duplicates", "Duplicates", "Exact SHA-256 duplicate clusters with hardlink detection"},
	{"stale", "Stale Files", "Inactive files, old logs, caches, and temporary data"},
	{"forecast", "Forecast", "Storage growth projection based on indexed snapshots"},
	{"audit", "Trash & Audit", "Restore trashed files and review cleanup history"},
}

type desktopApp struct {
	fyneApp   fyne.App
	win       fyne.Window
	client    *Client
	sockPath  string
	daemonCmd *exec.Cmd

	mu           sync.Mutex
	dupSelected  map[int64]bool
	staleSelect  map[int64]bool
	lastDupRep   DedupReport
	lastStaleRep StaleReport
	dupPage      int
	dupTotalPg   int
	staleDays    int
	stalePage    int
	staleTotalPg int
	selectedRoot string
	activePage   string

	// Chrome
	navItems   map[string]*navItem
	pageViews  map[string]fyne.CanvasObject
	pageHost   *fyne.Container
	pageTitle  *canvas.Text
	pageSub    *canvas.Text
	statusDot  *canvas.Rectangle
	statusText *canvas.Text

	// Dashboard widgets
	dashDiskMeta   *canvas.Text
	dashDiskBar    *segmentedBar
	dashDiskLegend *fyne.Container
	kpiTotal       *kpiCard
	kpiDup         *kpiCard
	kpiStale       *kpiCard
	kpiReclaim     *kpiCard
	dashCatBox     *fyne.Container
	dashRecBox     *fyne.Container

	// Scan widgets
	scanPathEntry *widget.Entry
	scanWorkers   *widget.Slider
	scanWorkerLbl *canvas.Text
	scanStartBtn  *widget.Button
	scanProgress  *widget.ProgressBarInfinite
	scanStatusLbl *canvas.Text
	snapBox       *fyne.Container

	// Duplicates widgets
	dupSummaryLbl *canvas.Text
	dupListBox    *fyne.Container
	dupPageLbl    *canvas.Text

	// Stale widgets
	staleSummaryLbl *canvas.Text
	staleListBox    *fyne.Container
	stalePageLbl    *canvas.Text

	// Forecast widgets
	rootSelect  *widget.Select
	kpiFcModel  *kpiCard
	kpiFcGrowth *kpiCard
	kpiFcFull   *kpiCard
	fcChart     *forecastChart
	fcRecsBox   *fyne.Container

	// Audit widgets
	auditBox *fyne.Container
}

func main() {
	sockFlag := flag.String("socket", DefaultSocketPath(), "Unix domain socket path for dentry daemon")
	scanFlag := flag.String("scan", "", "Optional directory path to prefill and scan immediately on launch")
	flag.Parse()

	a := app.NewWithID("dev.dentry.optimizer")
	a.Settings().SetTheme(dentryTheme{})
	win := a.NewWindow("Dentry — Storage Optimizer")
	win.Resize(fyne.NewSize(1160, 760))

	d := &desktopApp{
		fyneApp:      a,
		win:          win,
		client:       NewClient(*sockFlag),
		sockPath:     *sockFlag,
		dupSelected:  map[int64]bool{},
		staleSelect:  map[int64]bool{},
		dupPage:      1,
		dupTotalPg:   1,
		staleDays:    30,
		stalePage:    1,
		staleTotalPg: 1,
		navItems:     map[string]*navItem{},
		pageViews:    map[string]fyne.CanvasObject{},
	}

	d.ensureDaemon()
	win.SetContent(d.buildUI())
	d.selectPage("dashboard")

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
				d.selectPage("scan")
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
	bin, projectRoot := findDaemonBinary()
	if bin == "" {
		return
	}
	args := []string{"serve", "--socket", d.sockPath}
	if projectRoot != "" {
		dbPath := filepath.Join(projectRoot, "data", "optimizer.db")
		schemaPath := filepath.Join(projectRoot, "shared", "schema.sql")
		if _, err := os.Stat(schemaPath); err == nil {
			args = append(args, "--db", dbPath, "--schema", schemaPath)
		}
	}
	cmd := exec.Command(bin, args...)
	if projectRoot != "" {
		cmd.Dir = projectRoot
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return
	}
	d.daemonCmd = cmd

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := d.client.Health(); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func findDaemonBinary() (binPath string, projectRoot string) {
	type candidate struct {
		bin  string
		root string
	}
	var list []candidate
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		list = append(list,
			candidate{filepath.Join(exeDir, "dentry"), filepath.Clean(filepath.Join(exeDir, ".."))},
			candidate{filepath.Join(exeDir, "..", "..", "go-core", "bin", "dentry"), filepath.Clean(filepath.Join(exeDir, "..", ".."))},
		)
	}
	if cwd, err := os.Getwd(); err == nil {
		list = append(list,
			candidate{filepath.Join(cwd, "go-core", "bin", "dentry"), cwd},
			candidate{filepath.Join(cwd, "..", "go-core", "bin", "dentry"), filepath.Clean(filepath.Join(cwd, ".."))},
		)
	}
	for _, c := range list {
		if info, err := os.Stat(c.bin); err == nil && !info.IsDir() {
			return c.bin, c.root
		}
	}
	if p, err := exec.LookPath("dentry"); err == nil {
		return p, ""
	}
	return "", ""
}

func (d *desktopApp) buildUI() fyne.CanvasObject {
	// Pre-build pages
	d.pageViews["dashboard"] = d.buildDashboardPage()
	d.pageViews["scan"] = d.buildScanPage()
	d.pageViews["duplicates"] = d.buildDuplicatesPage()
	d.pageViews["stale"] = d.buildStalePage()
	d.pageViews["forecast"] = d.buildForecastPage()
	d.pageViews["audit"] = d.buildAuditPage()

	sidebar := d.buildSidebar()
	sideSep := canvas.NewRectangle(colSeparator)
	sideSep.SetMinSize(fyne.NewSize(1, 0))

	d.pageTitle = canvas.NewText("Dashboard", colTextPrimary)
	d.pageTitle.TextSize = 20
	d.pageTitle.TextStyle = fyne.TextStyle{Bold: true}
	d.pageSub = canvas.NewText("", colTextSecondary)
	d.pageSub.TextSize = 12.5

	refreshBtn := widget.NewButtonWithIcon("Refresh", theme.ViewRefreshIcon(), func() {
		go d.refreshAll()
	})
	header := container.NewBorder(
		nil, nil, nil,
		container.NewCenter(refreshBtn),
		container.NewVBox(d.pageTitle, d.pageSub),
	)
	headSep := canvas.NewRectangle(colSeparator)
	headSep.SetMinSize(fyne.NewSize(0, 1))

	d.pageHost = container.NewStack()

	mainArea := container.NewBorder(
		container.NewVBox(container.NewPadded(header), headSep),
		nil, nil, nil,
		container.NewPadded(d.pageHost),
	)

	return container.NewBorder(nil, nil, container.NewHBox(sidebar, sideSep), nil, mainArea)
}

func (d *desktopApp) buildSidebar() fyne.CanvasObject {
	bg := canvas.NewRectangle(colSidebarBg)
	bg.SetMinSize(fyne.NewSize(218, 0))

	brand := canvas.NewText("Dentry", colTextPrimary)
	brand.TextSize = 17
	brand.TextStyle = fyne.TextStyle{Bold: true}
	brandSub := canvas.NewText("Storage Optimizer", colTextMuted)
	brandSub.TextSize = 11.5
	brandBox := container.NewPadded(container.NewVBox(brand, brandSub))

	addItem := func(key, label string, icon fyne.Resource) *navItem {
		it := newNavItem(label, icon, func() {
			d.selectPage(key)
		})
		d.navItems[key] = it
		return it
	}

	navList := container.NewVBox(
		sectionLabel("OVERVIEW"),
		addItem("dashboard", "Dashboard", theme.HomeIcon()),
		sectionLabel("STORAGE"),
		addItem("scan", "Scan & Index", theme.SearchIcon()),
		addItem("duplicates", "Duplicates", theme.ContentCopyIcon()),
		addItem("stale", "Stale Files", theme.HistoryIcon()),
		addItem("forecast", "Forecast", theme.StorageIcon()),
		sectionLabel("SAFETY"),
		addItem("audit", "Trash & Audit", theme.DeleteIcon()),
	)

	// Footer daemon status pill
	d.statusDot = canvas.NewRectangle(colWarning)
	d.statusDot.CornerRadius = 4
	d.statusDot.SetMinSize(fyne.NewSize(8, 8))
	d.statusText = canvas.NewText("Connecting…", colTextSecondary)
	d.statusText.TextSize = 11.5
	statusRow := container.NewHBox(container.NewCenter(d.statusDot), d.statusText)
	statusBg := canvas.NewRectangle(colInputBg)
	statusBg.CornerRadius = 7
	statusBg.StrokeColor = colBorder
	statusBg.StrokeWidth = 1
	footer := container.NewPadded(container.NewStack(statusBg, container.NewPadded(statusRow)))

	content := container.NewBorder(
		container.NewVBox(brandBox, widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), footer),
		nil, nil,
		container.NewPadded(navList),
	)
	return container.NewStack(bg, content)
}

func (d *desktopApp) selectPage(key string) {
	d.activePage = key
	for k, it := range d.navItems {
		it.SetActive(k == key)
	}
	for _, p := range appPages {
		if p.key == key {
			d.pageTitle.Text = p.title
			d.pageTitle.Refresh()
			d.pageSub.Text = p.subtitle
			d.pageSub.Refresh()
			break
		}
	}
	if view, ok := d.pageViews[key]; ok {
		d.pageHost.Objects = []fyne.CanvasObject{view}
		d.pageHost.Refresh()
	}
}

func (d *desktopApp) buildDashboardPage() fyne.CanvasObject {
	d.dashDiskMeta = canvas.NewText("Checking partition capacity…", colTextSecondary)
	d.dashDiskMeta.TextSize = 12.5
	d.dashDiskBar = newSegmentedBar()
	d.dashDiskLegend = container.NewHBox()

	diskCard := makeTitledCard(
		"Disk Overview",
		"",
		container.NewVBox(d.dashDiskMeta, d.dashDiskBar, d.dashDiskLegend),
	)

	d.kpiTotal = newKPICard("Total Indexed", colTextPrimary)
	d.kpiDup = newKPICard("Duplicate Waste", colDuplicate)
	d.kpiStale = newKPICard("Stale Storage", colWarning)
	d.kpiReclaim = newKPICard("Reclaimable", colSuccess)

	kpis := container.NewGridWithColumns(4,
		d.kpiTotal.root,
		d.kpiDup.root,
		d.kpiStale.root,
		d.kpiReclaim.root,
	)

	d.dashCatBox = container.NewVBox(mutedLine("No categories indexed yet."))
	d.dashRecBox = container.NewVBox(mutedLine("No recommendations yet."))

	bottom := container.NewGridWithColumns(2,
		makeTitledCard("Storage Categories", "Indexed files grouped by classification", d.dashCatBox),
		makeTitledCard("Recommendations", "Actionable cleanup & capacity guidance", d.dashRecBox),
	)

	return container.NewVScroll(container.NewVBox(diskCard, kpis, bottom))
}

func (d *desktopApp) buildScanPage() fyne.CanvasObject {
	home, _ := os.UserHomeDir()
	d.scanPathEntry = widget.NewEntry()
	d.scanPathEntry.SetPlaceHolder("/path/to/directory")
	if home != "" {
		d.scanPathEntry.SetText(filepath.Join(home, "Documents"))
	}

	browseBtn := widget.NewButtonWithIcon("Browse…", theme.FolderOpenIcon(), func() {
		dialog.NewFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil || uri == nil {
				return
			}
			d.scanPathEntry.SetText(uri.Path())
		}, d.win).Show()
	})

	chips := container.NewHBox(mutedLine("Quick:"))
	if home != "" {
		for _, c := range []struct{ label, path string }{
			{"Documents", filepath.Join(home, "Documents")},
			{"Downloads", filepath.Join(home, "Downloads")},
			{"Home", home},
			{"/tmp", "/tmp"},
		} {
			target := c.path
			chips.Add(widget.NewButton(c.label, func() {
				d.scanPathEntry.SetText(target)
			}))
		}
	}

	maxW := float64(runtime.NumCPU() * 2)
	if maxW < 4 {
		maxW = 4
	}
	d.scanWorkers = widget.NewSlider(1, maxW)
	d.scanWorkers.Value = float64(runtime.NumCPU())
	d.scanWorkers.Step = 1
	d.scanWorkerLbl = canvas.NewText(fmt.Sprintf("%d workers", int(d.scanWorkers.Value)), colTextPrimary)
	d.scanWorkerLbl.TextSize = 12.5
	d.scanWorkerLbl.TextStyle = fyne.TextStyle{Bold: true}
	d.scanWorkers.OnChanged = func(v float64) {
		d.scanWorkerLbl.Text = fmt.Sprintf("%d workers", int(v))
		d.scanWorkerLbl.Refresh()
	}

	d.scanStartBtn = widget.NewButtonWithIcon("Start Scan", theme.MediaPlayIcon(), func() {
		d.triggerScan()
	})
	d.scanStartBtn.Importance = widget.HighImportance

	d.scanProgress = widget.NewProgressBarInfinite()
	d.scanProgress.Hide()
	d.scanStatusLbl = canvas.NewText("Ready to scan", colTextSecondary)
	d.scanStatusLbl.TextSize = 12.5

	d.snapBox = container.NewVBox(mutedLine("No snapshots recorded yet."))

	form := makeTitledCard(
		"Directory Scanner",
		"Concurrent POSIX traversal with automatic pruning and deduplication",
		container.NewVBox(
			container.NewBorder(nil, nil, nil, browseBtn, d.scanPathEntry),
			chips,
			container.NewBorder(nil, nil, nil, d.scanWorkerLbl, d.scanWorkers),
			container.NewHBox(d.scanStartBtn, layout.NewSpacer(), d.scanStatusLbl),
			d.scanProgress,
		),
	)

	snaps := makeTitledCard("Recent Snapshots", "Used for growth tracking and forecasting", d.snapBox)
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
	d.setScanStatus("Scanning "+path+"…", colAccent)

	go func() {
		if err := d.client.StartScan(path, workers); err != nil {
			fyne.Do(func() {
				d.scanStartBtn.Enable()
				d.scanProgress.Hide()
				d.setScanStatus("Error: "+err.Error(), colDanger)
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
					d.setScanStatus("Polling error: "+err.Error(), colDanger)
				})
				return
			}
			if st.Status == "scanning" {
				fyne.Do(func() {
					d.setScanStatus(fmt.Sprintf("%d files indexed (%s)", st.FilesScanned, fmtBytes(st.TotalBytes)), colTextSecondary)
				})
				continue
			}
			fyne.Do(func() {
				d.scanStartBtn.Enable()
				d.scanProgress.Hide()
				if st.Status == "completed" {
					d.setScanStatus(fmt.Sprintf("Completed: %d files (%s), %d pruned", st.FilesScanned, fmtBytes(st.TotalBytes), st.PrunedRows), colSuccess)
				} else {
					d.setScanStatus("Failed: "+st.Error, colDanger)
				}
			})
			d.refreshAll()
			return
		}
	}()
}

func (d *desktopApp) setScanStatus(msg string, col color.Color) {
	d.scanStatusLbl.Text = msg
	d.scanStatusLbl.Color = col
	d.scanStatusLbl.Refresh()
}

func (d *desktopApp) buildDuplicatesPage() fyne.CanvasObject {
	d.dupSummaryLbl = canvas.NewText("0 duplicate groups", colTextSecondary)
	d.dupSummaryLbl.TextSize = 12.5
	d.dupListBox = container.NewVBox()
	d.dupPageLbl = canvas.NewText("1 / 1", colTextSecondary)
	d.dupPageLbl.TextSize = 12

	selectCopiesBtn := widget.NewButton("Select Copies", func() {
		d.mu.Lock()
		for _, g := range d.lastDupRep.Groups {
			for idx, f := range g.Files {
				if idx > 0 && !f.IsHardlink && f.Category != "system_protected" {
					d.dupSelected[f.ID] = true
				}
			}
		}
		d.mu.Unlock()
		go d.loadDuplicates()
	})
	trashBtn := widget.NewButtonWithIcon("Move to Trash", theme.DeleteIcon(), func() {
		d.confirmAction(d.dupSelected, "trash")
	})
	permBtn := widget.NewButton("Delete Permanently", func() {
		d.confirmAction(d.dupSelected, "permanent")
	})
	permBtn.Importance = widget.DangerImportance

	prevBtn := widget.NewButton("Previous", func() {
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

	top := container.NewHBox(d.dupSummaryLbl, layout.NewSpacer(), selectCopiesBtn, trashBtn, permBtn)
	bottom := container.NewHBox(layout.NewSpacer(), prevBtn, container.NewCenter(d.dupPageLbl), nextBtn, layout.NewSpacer())
	return container.NewBorder(
		container.NewVBox(top, widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), bottom),
		nil, nil,
		container.NewVScroll(d.dupListBox),
	)
}

func (d *desktopApp) buildStalePage() fyne.CanvasObject {
	d.staleSummaryLbl = canvas.NewText("0 stale files", colTextSecondary)
	d.staleSummaryLbl.TextSize = 12.5
	d.staleListBox = container.NewVBox()
	d.stalePageLbl = canvas.NewText("1 / 1", colTextSecondary)
	d.stalePageLbl.TextSize = 12

	ageBar := container.NewHBox(mutedLine("Inactive:"))
	for _, days := range []int{30, 60, 90, 180, 365} {
		dd := days
		label := fmt.Sprintf("%dd", dd)
		if dd == 365 {
			label = "1y"
		}
		ageBar.Add(widget.NewButton(label, func() {
			d.staleDays = dd
			d.stalePage = 1
			go d.loadStale()
		}))
	}

	junkBtn := widget.NewButton("Select Junk Only", func() {
		d.mu.Lock()
		for _, f := range d.lastStaleRep.Files {
			switch f.Category {
			case "temp", "system_cache", "system_log", "crash_dump":
				d.staleSelect[f.ID] = true
			}
		}
		d.mu.Unlock()
		go d.loadStale()
	})
	trashBtn := widget.NewButtonWithIcon("Move to Trash", theme.DeleteIcon(), func() {
		d.confirmAction(d.staleSelect, "trash")
	})
	permBtn := widget.NewButton("Delete Permanently", func() {
		d.confirmAction(d.staleSelect, "permanent")
	})
	permBtn.Importance = widget.DangerImportance

	prevBtn := widget.NewButton("Previous", func() {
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
		container.NewHBox(ageBar, layout.NewSpacer(), junkBtn, trashBtn, permBtn),
		d.staleSummaryLbl,
	)
	bottom := container.NewHBox(layout.NewSpacer(), prevBtn, container.NewCenter(d.stalePageLbl), nextBtn, layout.NewSpacer())
	return container.NewBorder(
		container.NewVBox(top, widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), bottom),
		nil, nil,
		container.NewVScroll(d.staleListBox),
	)
}

func (d *desktopApp) buildForecastPage() fyne.CanvasObject {
	d.rootSelect = widget.NewSelect([]string{}, func(selected string) {
		if selected != d.selectedRoot {
			d.selectedRoot = selected
			go d.loadAnalysis()
		}
	})

	d.kpiFcModel = newKPICard("Selected Model", colTextPrimary)
	d.kpiFcGrowth = newKPICard("Daily Growth", colAccent)
	d.kpiFcFull = newKPICard("Estimated Full", colWarning)

	d.fcChart = newForecastChart()
	d.fcRecsBox = container.NewVBox()

	kpis := container.NewGridWithColumns(3,
		d.kpiFcModel.root,
		d.kpiFcGrowth.root,
		d.kpiFcFull.root,
	)

	rootRow := container.NewHBox(mutedLine("Indexed root:"), d.rootSelect)
	chartCard := makeTitledCard("30-Day Growth Projection", "Real historical snapshots paired with Go ML trend forecast", d.fcChart)
	recsCard := makeTitledCard("Insights & Recommendations", "", d.fcRecsBox)

	return container.NewVScroll(container.NewVBox(rootRow, kpis, chartCard, recsCard))
}

func (d *desktopApp) buildAuditPage() fyne.CanvasObject {
	d.auditBox = container.NewVBox(mutedLine("No cleanup actions logged yet."))
	return container.NewVScroll(makeTitledCard(
		"FreeDesktop XDG Trash & Audit History",
		"Entries are preserved permanently; restored items remain visible with status RESTORED",
		d.auditBox,
	))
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
	msg := fmt.Sprintf("Move %d selected file(s) to Trash? You can restore them from Trash & Audit.", len(ids))
	if mode == "permanent" {
		title = "Permanently Delete Files"
		msg = fmt.Sprintf("Permanently delete %d file(s)? This cannot be undone.", len(ids))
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
				dialog.ShowInformation("Action Complete", fmt.Sprintf("Processed %d file(s), freed %s.", resp.ProcessedCount, fmtBytes(resp.FreedBytes)), d.win)
			})
			d.refreshAll()
		}()
	}, d.win)
}

func (d *desktopApp) refreshAll() {
	health, err := d.client.Health()
	if err != nil {
		fyne.Do(func() {
			d.statusDot.FillColor = colWarning
			d.statusDot.Refresh()
			d.statusText.Text = "Daemon offline"
			d.statusText.Refresh()
		})
		return
	}
	fyne.Do(func() {
		d.statusDot.FillColor = colSuccess
		d.statusDot.Refresh()
		d.statusText.Text = fmt.Sprintf("Connected • v%s", health.Version)
		d.statusText.Refresh()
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
		if rep.Disk != nil && rep.Disk.TotalBytes > 0 {
			d.dashDiskMeta.Text = fmt.Sprintf("%s  •  %.1f%% used  (%s of %s)", rep.Disk.Path, rep.Disk.UsedPercent, fmtBytes(int64(rep.Disk.UsedBytes)), fmtBytes(int64(rep.Disk.TotalBytes)))
			d.dashDiskMeta.Refresh()

			var dupBytes, staleBytes, sysBytes float64
			if rep.Stats != nil {
				dupBytes = float64(rep.Stats.TotalWastedBytes)
				staleBytes = float64(rep.Stats.TotalStaleBytes)
				for _, c := range rep.Stats.Categories {
					if c.Category == "system_protected" {
						sysBytes += float64(c.TotalBytes)
					}
				}
			}
			used := float64(rep.Disk.UsedBytes)
			otherUsed := used - dupBytes - staleBytes - sysBytes
			if otherUsed < 0 {
				otherUsed = 0
			}
			segs := []barSegment{
				{"Used Data", otherUsed, colAccent},
				{"Duplicates", dupBytes, colDuplicate},
				{"Stale", staleBytes, colWarning},
				{"System", sysBytes, colSystem},
			}
			d.dashDiskBar.SetData(float64(rep.Disk.TotalBytes), segs)

			d.dashDiskLegend.RemoveAll()
			d.dashDiskLegend.Add(makeLegendItem(colAccent, "Used", fmtBytes(int64(used))))
			d.dashDiskLegend.Add(makeLegendItem(colDuplicate, "Duplicates", fmtBytes(int64(dupBytes))))
			d.dashDiskLegend.Add(makeLegendItem(colWarning, "Stale", fmtBytes(int64(staleBytes))))
			d.dashDiskLegend.Add(makeLegendItem(colTrackEmpty, "Free", fmtBytes(int64(rep.Disk.FreeBytes))))
			d.dashDiskLegend.Refresh()
		}

		if rep.Stats != nil {
			d.kpiTotal.set(fmtBytes(rep.Stats.TotalBytes), fmt.Sprintf("%d files indexed", rep.Stats.TotalFiles))
			d.kpiDup.set(fmtBytes(rep.Stats.TotalWastedBytes), fmt.Sprintf("%d groups • %d files", rep.Stats.TotalDuplicates, rep.Stats.TotalDuplicateFiles))
			d.kpiStale.set(fmtBytes(rep.Stats.TotalStaleBytes), fmt.Sprintf("%d files (30+ days)", rep.Stats.TotalStaleFiles))
			d.kpiReclaim.set(fmtBytes(rep.Stats.TotalWastedBytes+rep.Stats.TotalStaleBytes), "Safe cleanup potential")

			d.navItems["duplicates"].SetBadge(fmt.Sprintf("%d", rep.Stats.TotalDuplicates))
			d.navItems["stale"].SetBadge(fmt.Sprintf("%d", rep.Stats.TotalStaleFiles))

			d.dashCatBox.RemoveAll()
			if len(rep.Stats.Categories) == 0 {
				d.dashCatBox.Add(mutedLine("No categories indexed yet."))
			}
			for _, c := range rep.Stats.Categories {
				bar := newSegmentedBar()
				bar.SetData(float64(rep.Stats.TotalBytes), []barSegment{
					{c.Category, float64(c.TotalBytes), categoryColor(c.Category)},
				})
				rowHead := container.NewHBox(
					makeLegendItem(categoryColor(c.Category), humanCategory(c.Category), ""),
					layout.NewSpacer(),
					mutedLine(fmt.Sprintf("%s  (%d)", fmtBytes(c.TotalBytes), c.TotalFiles)),
				)
				d.dashCatBox.Add(container.NewVBox(rowHead, bar))
			}
			d.dashCatBox.Refresh()
		}

		renderRecs := func(box *fyne.Container) {
			box.RemoveAll()
			if len(rep.Recommendations) == 0 {
				box.Add(mutedLine("No active warnings or cleanup suggestions."))
			}
			for _, r := range rep.Recommendations {
				sevCol, sevBg := severityColors(r.Severity)
				title := canvas.NewText(r.Title, colTextPrimary)
				title.TextSize = 13
				title.TextStyle = fyne.TextStyle{Bold: true}
				msg := widget.NewLabel(r.Message)
				msg.Wrapping = fyne.TextWrapWord
				head := container.NewHBox(makePill(strings.ToUpper(r.Severity), sevCol, sevBg), title)
				box.Add(container.NewVBox(head, msg))
				box.Add(widget.NewSeparator())
			}
			box.Refresh()
		}
		renderRecs(d.dashRecBox)
		renderRecs(d.fcRecsBox)

		fc := rep.Forecast
		if fc.Status == "ready" {
			d.kpiFcModel.set(fc.Model, fmt.Sprintf("MAE %s • MAPE %.1f%%", fmtBytes(int64(fc.MAEBytes)), fc.MAPEPercent))
			d.kpiFcGrowth.set(fmtBytes(int64(fc.DailyGrowthBytes))+"/day", fmt.Sprintf("%d snapshots used", fc.SnapshotsUsed))
		} else {
			d.kpiFcModel.set("Warming Up", fmt.Sprintf("%d / %d snapshots", fc.SnapshotsUsed, fc.SnapshotsRequired))
			d.kpiFcGrowth.set("—", "Collect more daily scans")
		}
		if rep.Capacity != nil && rep.Capacity.DaysUntil100Percent != nil {
			d.kpiFcFull.set(fmt.Sprintf("%.0f days", *rep.Capacity.DaysUntil100Percent), "Projected 100% capacity")
		} else {
			d.kpiFcFull.set("Healthy", "Not projected full soon")
		}

		d.fcChart.SetData(snaps, fc.ForecastPoints)
	})
}

func (d *desktopApp) loadDuplicates() {
	rep, err := d.client.Duplicates(d.dupPage, 20)
	if err != nil {
		return
	}
	d.mu.Lock()
	d.lastDupRep = rep
	d.mu.Unlock()
	d.dupTotalPg = rep.TotalPages
	if d.dupTotalPg < 1 {
		d.dupTotalPg = 1
	}

	fyne.Do(func() {
		d.dupSummaryLbl.Text = fmt.Sprintf("%d groups  •  %d redundant files  •  %s wasted", rep.TotalGroups, rep.TotalDuplicateFiles, fmtBytes(rep.TotalWastedBytes))
		d.dupSummaryLbl.Refresh()
		d.dupPageLbl.Text = fmt.Sprintf("Page %d of %d", d.dupPage, d.dupTotalPg)
		d.dupPageLbl.Refresh()
		d.dupListBox.RemoveAll()
		if len(rep.Groups) == 0 {
			d.dupListBox.Add(container.NewPadded(mutedLine("No duplicate files found.")))
			d.dupListBox.Refresh()
			return
		}
		for _, g := range rep.Groups {
			short := g.ContentHash
			if len(short) > 12 {
				short = short[:12] + "…"
			}
			header := fmt.Sprintf("SHA-256 %s  •  %d copies  •  %s wasted", short, g.DuplicateCount, fmtBytes(g.WastedBytes))
			rows := container.NewVBox()
			for idx, f := range g.Files {
				file := f
				tag := "COPY"
				tagCol, tagBg := colWarning, color.NRGBA{R: 0xd9, G: 0xa4, B: 0x41, A: 0x28}
				if file.IsHardlink {
					tag = "HARDLINK"
					tagCol, tagBg = colDuplicate, color.NRGBA{R: 0x8f, G: 0x83, B: 0xd8, A: 0x28}
				} else if idx == 0 {
					tag = "ORIGINAL"
					tagCol, tagBg = colSuccess, color.NRGBA{R: 0x57, G: 0xc2, B: 0x7d, A: 0x28}
				}
				cb := widget.NewCheck(file.Path, func(on bool) {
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
				sizeTxt := canvas.NewText(fmtBytes(file.Size), colTextSecondary)
				sizeTxt.TextSize = 12
				rows.Add(container.NewBorder(nil, nil, makePill(tag, tagCol, tagBg), sizeTxt, cb))
			}
			d.dupListBox.Add(makeTitledCard(header, "", rows))
		}
		d.dupListBox.Refresh()
	})
}

func (d *desktopApp) loadStale() {
	rep, err := d.client.Stale(d.staleDays, d.stalePage, 40)
	if err != nil {
		return
	}
	d.mu.Lock()
	d.lastStaleRep = rep
	d.mu.Unlock()
	d.staleTotalPg = rep.TotalPages
	if d.staleTotalPg < 1 {
		d.staleTotalPg = 1
	}

	fyne.Do(func() {
		d.staleSummaryLbl.Text = fmt.Sprintf("%d stale files (%d+ days)  •  %s total", rep.TotalFiles, d.staleDays, fmtBytes(rep.TotalBytes))
		d.staleSummaryLbl.Refresh()
		d.stalePageLbl.Text = fmt.Sprintf("Page %d of %d", d.stalePage, d.staleTotalPg)
		d.stalePageLbl.Refresh()
		d.staleListBox.RemoveAll()
		if len(rep.Files) == 0 {
			d.staleListBox.Add(container.NewPadded(mutedLine("No stale files match this threshold.")))
			d.staleListBox.Refresh()
			return
		}
		for _, f := range rep.Files {
			file := f
			cb := widget.NewCheck(file.Path, func(on bool) {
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
			scorePill := makePill(fmt.Sprintf("%.2f", file.StalenessScore), colTextPrimary, color.NRGBA{R: 0x3b, G: 0x3b, B: 0x3b, A: 0xff})
			catCol := categoryColor(file.Category)
			catPill := makePill(strings.ToUpper(humanCategory(file.Category)), catCol, color.NRGBA{R: catCol.R, G: catCol.G, B: catCol.B, A: 0x26})
			sizeTxt := canvas.NewText(fmtBytes(file.Size), colTextSecondary)
			sizeTxt.TextSize = 12

			row := container.NewBorder(nil, nil, container.NewHBox(scorePill, catPill), sizeTxt, cb)
			d.staleListBox.Add(row)
			d.staleListBox.Add(widget.NewSeparator())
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
			d.snapBox.Add(mutedLine("No snapshots recorded yet."))
			d.snapBox.Refresh()
			return
		}
		for i := len(snaps) - 1; i >= 0; i-- {
			s := snaps[i]
			row := container.NewHBox(
				makePill(fmt.Sprintf("#%d", s.ID), colTextSecondary, color.NRGBA{R: 0x36, G: 0x36, B: 0x36, A: 0xff}),
				canvas.NewText(s.ScannedAt.Format("2006-01-02 15:04"), colTextSecondary),
				widget.NewLabel(s.RootPath),
				layout.NewSpacer(),
				canvas.NewText(fmt.Sprintf("%d files  •  %s", s.TotalFiles, fmtBytes(s.TotalBytes)), colTextPrimary),
			)
			d.snapBox.Add(row)
			d.snapBox.Add(widget.NewSeparator())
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
		d.navItems["audit"].SetBadge(fmt.Sprintf("%d", len(logs)))
		d.auditBox.RemoveAll()
		if len(logs) == 0 {
			d.auditBox.Add(mutedLine("No cleanup actions recorded yet."))
			d.auditBox.Refresh()
			return
		}
		for _, l := range logs {
			entry := l
			modeCol, modeBg := colWarning, color.NRGBA{R: 0xd9, G: 0xa4, B: 0x41, A: 0x26}
			if entry.ActionMode == "permanent" {
				modeCol, modeBg = colDanger, color.NRGBA{R: 0xd9, G: 0x5c, B: 0x5c, A: 0x26}
			}
			var right fyne.CanvasObject
			if entry.ActionMode == "trash" && entry.Status != "restored" {
				right = widget.NewButton("Restore", func() {
					go func() {
						if err := d.client.RestoreAction(entry.ID); err != nil {
							fyne.Do(func() { dialog.ShowError(err, d.win) })
							return
						}
						d.refreshAll()
					}()
				})
			} else {
				right = makePill(strings.ToUpper(entry.Status), colTextSecondary, color.NRGBA{R: 0x36, G: 0x36, B: 0x36, A: 0xff})
			}
			left := container.NewHBox(
				makePill(fmt.Sprintf("#%d", entry.ID), colTextSecondary, color.NRGBA{R: 0x36, G: 0x36, B: 0x36, A: 0xff}),
				makePill(strings.ToUpper(entry.ActionMode), modeCol, modeBg),
			)
			meta := canvas.NewText(fmt.Sprintf("%s  •  %s", fmtBytes(entry.FileSize), entry.PerformedAt.Format("2006-01-02 15:04")), colTextSecondary)
			meta.TextSize = 11.5
			mid := container.NewVBox(widget.NewLabel(entry.FilePath), meta)
			d.auditBox.Add(container.NewBorder(nil, nil, left, container.NewCenter(right), mid))
			d.auditBox.Add(widget.NewSeparator())
		}
		d.auditBox.Refresh()
	})
}

func mutedLine(text string) fyne.CanvasObject {
	t := canvas.NewText(text, colTextSecondary)
	t.TextSize = 12
	return t
}

func categoryColor(cat string) color.NRGBA {
	switch cat {
	case "user":
		return colAccent
	case "system_protected":
		return colSystem
	case "system_log", "system_cache", "temp":
		return colWarning
	case "crash_dump":
		return colDanger
	default:
		return colTextMuted
	}
}

func humanCategory(cat string) string {
	switch cat {
	case "user":
		return "User"
	case "system_protected":
		return "Protected"
	case "system_log":
		return "Logs"
	case "system_cache":
		return "Cache"
	case "temp":
		return "Temp"
	case "crash_dump":
		return "Crash Dumps"
	default:
		return cat
	}
}

func severityColors(sev string) (fg, bg color.NRGBA) {
	switch sev {
	case "critical":
		return colDanger, color.NRGBA{R: 0xd9, G: 0x5c, B: 0x5c, A: 0x26}
	case "high", "warning":
		return colWarning, color.NRGBA{R: 0xd9, G: 0xa4, B: 0x41, A: 0x26}
	case "medium":
		return colDuplicate, color.NRGBA{R: 0x8f, G: 0x83, B: 0xd8, A: 0x26}
	default:
		return colAccent, colAccentSoft
	}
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
