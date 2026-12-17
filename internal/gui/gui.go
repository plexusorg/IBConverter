//go:build !nogui

package gui

import (
	"embed"
	"io/fs"
	"log/slog"
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed frontend
var frontend embed.FS

// After changing icon.png, run go generate ./internal/gui to refresh the Windows executable icon.
//
//go:generate go run github.com/tc-hib/go-winres@v0.3.3 make --in winres.json --arch amd64,arm64 --out icon
//go:embed icon.png
var icon []byte

// Launcher returns a function that opens the GUI and blocks until the window is closed.
// version is the version as people see it, such as "v1.0.0" or "Canary 0bde696".
func Launcher(version string) func() error {
	return func() error { return run(version) }
}

func run(version string) error {
	if err := ensureWebView(); err != nil {
		return err
	}
	assets, err := fs.Sub(frontend, "frontend")
	if err != nil {
		return err
	}

	svc := &Service{}
	defer svc.Close()
	app := application.New(application.Options{
		Name:     "IBConverter",
		Icon:     icon,
		Services: []application.Service{application.NewService(svc)},
		Assets:   application.AssetOptions{Handler: application.BundledAssetFileServer(assets)},
		LogLevel: slog.LevelError,
		Mac:      application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: true},
	})

	opts := application.WebviewWindowOptions{
		Title:          "IBConverter " + version,
		Width:          1280,
		Height:         800,
		MinWidth:       720,
		MinHeight:      480,
		Hidden:         true,
		EnableFileDrop: true,
		URL:            "/",
	}
	if runtime.GOOS == "windows" {
		// Windows 11's Mica material shows through the page background.
		opts.BackgroundType = application.BackgroundTypeTranslucent
		opts.Windows.BackdropType = application.Mica
	}
	win := app.Window.NewWithOptions(opts)
	svc.window = win

	win.OnWindowEvent(events.Common.WindowFilesDropped, func(e *application.WindowEvent) {
		files := e.Context().DroppedFiles()
		if len(files) == 0 {
			return
		}
		f, err := svc.load(files[0])
		if err != nil {
			app.Event.Emit("load-error", err.Error())
			return
		}
		app.Event.Emit("file-loaded", f)
	})

	// The window starts hidden so it can be sized to the screen before anyone sees it.
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		fitToScreen(app, win)
		win.Show()
	})

	return app.Run()
}

// fitToScreen makes the window wide enough for both panes to show the longest line of
// the Plex header without wrapping, as long as the screen has room for it.
func fitToScreen(app *application.App, win *application.WebviewWindow) {
	if s := app.Screen.GetPrimary(); s != nil {
		win.SetSize(min(1480, s.WorkArea.Width*9/10), min(900, s.WorkArea.Height*85/100))
	}
	win.Center()
}
