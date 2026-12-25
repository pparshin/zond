package desktop

import (
	"context"
	"embed"
	"io/fs"
	"log/slog"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/updater"
)

//go:embed all:ui
var uiAssets embed.FS

//go:embed appicon.png
var appIcon []byte

// Run starts the Wails v3 desktop shell around the headless app.Service.
// All Wails dependencies are strictly isolated in internal/desktop (§2, §3).
func Run(ctx context.Context, svc *app.Service, logger *slog.Logger) error {
	uiSub, err := fs.Sub(uiAssets, "ui")
	if err != nil {
		return err
	}

	var mainWin *application.WebviewWindow
	var dirty atomic.Bool

	bridge, err := NewBridge(svc, &dirty)
	if err != nil {
		return err
	}

	var winOpts application.WindowsOptions
	if cacheDir := svc.Paths().CacheDir; cacheDir != "" {
		winOpts.WebviewUserDataPath = filepath.Join(cacheDir, "webview2")
	}

	updateCtx, cancelUpdate := context.WithCancel(ctx)
	defer cancelUpdate()

	wailsApp := application.New(application.Options{
		Name:        "Zond",
		Description: "Local desktop REST and unary gRPC client",
		Icon:        appIcon,
		Logger:      logger,
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		Windows: winOpts,
		Services: []application.Service{
			application.NewService(bridge),
		},
		Assets: application.AssetOptions{
			Handler:        application.AssetFileServerFS(uiSub),
			Middleware:     securityHeadersMiddleware,
			DisableLogging: true,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "app.zond.desktop",
			OnSecondInstanceLaunch: func(_ application.SecondInstanceData) {
				if mainWin != nil {
					mainWin.Show()
					mainWin.Focus()
				}
			},
		},
		OnShutdown: func() {
			cancelUpdate()
			svc.Shutdown()
		},
	})

	bridge.attachApp(wailsApp)

	svc.SetEventHandler(func(name string, payload any) {
		wailsApp.Event.Emit(name, payload)
	})

	mainWin = wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:               "main",
		Title:              "Zond",
		Width:              1360,
		Height:             860,
		MinWidth:           920,
		MinHeight:          620,
		URL:                "/",
		UseApplicationMenu: true,
		Windows: application.WindowsWindow{
			Theme: application.SystemDefault,
		},
	})
	bridge.attachWindow(mainWin)

	// Confirm before closing if the frontend reports unsaved changes (§1).
	mainWin.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if !dirty.Load() {
			return
		}
		e.Cancel()
		wailsApp.Event.Emit("app:confirm-close", nil)
	})

	// Reapply the Dock icon once macOS finishes activating the process so bare
	// binary launches (outside Zond.app) do not stay on the generic exec icon.
	if runtime.GOOS == "darwin" {
		wailsApp.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(_ *application.ApplicationEvent) {
			wailsApp.SetIcon(appIcon)
		})
	}

	// Build native application menu (§1).
	menu := buildAppMenu(wailsApp, svc, bridge, svc.ResolvedLanguage())
	wailsApp.Menu.SetApplicationMenu(menu)

	// Reopen last workspace or create Default workspace in ~/.zond on first launch (without sending any requests, §1).
	if _, openErr := svc.EnsureInitialWorkspace(); openErr != nil {
		logger.Warn("could not initialize workspace", "error", openErr.Error())
	}

	// Run background update check (if enabled in settings) and clean up previous update artifacts.
	go svc.StartAutoUpdateCheck(updateCtx)

	// Tie parent context cancellation (SIGINT/SIGTERM) to graceful Wails shutdown.
	go func() {
		<-ctx.Done()
		wailsApp.Quit()
	}()

	return wailsApp.Run()
}

// securityHeadersMiddleware adds strict Content-Security-Policy and anti-framing headers
// so untrusted API responses or embedded content cannot execute scripts or navigate away (§7).
func securityHeadersMiddleware(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func buildAppMenu(wailsApp *application.App, svc *app.Service, bridge *Bridge, lang string) *application.Menu {
	s := stringsForLang(lang)
	menu := application.NewMenu()

	if runtime.GOOS == "darwin" {
		menu.AddRole(application.AppMenu)
	}

	fileMenu := menu.AddSubmenu(s.menuFile)
	fileMenu.Add(s.menuNewWorkspace).OnClick(func(_ *application.Context) {
		wailsApp.Event.Emit("menu:create-workspace", nil)
	})
	fileMenu.Add(s.menuOpenWorkspace).OnClick(func(_ *application.Context) {
		if state, err := bridge.PickAndOpenWorkspace(); err == nil && state.WorkspaceDir != "" {
			wailsApp.Event.Emit("workspace:opened", state)
		}
	})
	fileMenu.AddSeparator()
	fileMenu.Add(s.menuImportJSON).OnClick(func(_ *application.Context) {
		wailsApp.Event.Emit("menu:import", nil)
	})
	fileMenu.Add(s.menuExportJSON).OnClick(func(_ *application.Context) {
		wailsApp.Event.Emit("menu:export", nil)
	})
	if runtime.GOOS != "darwin" {
		fileMenu.AddSeparator()
		fileMenu.Add(s.menuQuit).OnClick(func(_ *application.Context) {
			wailsApp.Quit()
		})
	}

	if runtime.GOOS == "darwin" {
		menu.AddRole(application.EditMenu)
	}

	helpMenu := menu.AddSubmenu(s.menuHelp)
	helpMenu.Add(s.menuOpenLogDir).OnClick(func(_ *application.Context) {
		_ = openInOSFileManager(svc.Paths().LogDir)
	})
	helpMenu.Add(s.menuOpenConfigDir).OnClick(func(_ *application.Context) {
		_ = openInOSFileManager(svc.Paths().ConfigDir)
	})
	helpMenu.Add(s.menuOpenWorkspaces).OnClick(func(_ *application.Context) {
		_ = openInOSFileManager(svc.Paths().WorkspacesDir)
	})
	helpMenu.AddSeparator()
	helpMenu.Add(s.menuCheckUpdates).OnClick(func(_ *application.Context) {
		wailsApp.Event.Emit("menu:check-updates", nil)
	})
	helpMenu.Add(s.menuAbout).OnClick(func(_ *application.Context) {
		wailsApp.Event.Emit("menu:about", nil)
	})

	return menu
}

func openInOSFileManager(dir string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", dir).Start()
	case "windows":
		return exec.Command("explorer.exe", dir).Start()
	default:
		return exec.Command("xdg-open", dir).Start()
	}
}

func openExternalReleaseURL(rawURL string) error {
	if err := updater.ValidateReleaseURL(rawURL); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", rawURL).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}
