<p align="center"><img src="assets/logo.png" width="180" alt="IBConverter logo"></p>

# IBConverter

IBConverter takes the permanent ban list from a TotalFreedomMod server and turns it into an `indefbans.yml` for [Plex](https://github.com/plexusorg/Plex).

Give it the ban file from whatever version of TotalFreedomMod you were running. Depending on the version, that's `permban.yml`, `permbans.yml`, `indefinitebans.yml`, or `permbans.json`, and IBConverter figures out which one it's looking at. It handles the original TotalFreedomMod plus the TotalFreedomMC, AtlasMediaGroup, and tfreedomorg forks, mostly to cover the small differences between them. Whichever one you had, your file should just work.

## Download

Get the latest build for your OS from the [releases page](https://github.com/plexusorg/IBConverter/releases). There's nothing to install. The window is drawn by the web engine your OS already has, so Windows 10 needs Microsoft's [WebView2 runtime](https://developer.microsoft.com/microsoft-edge/webview2/) if it isn't there yet (Windows 11 comes with it), and Linux needs WebKitGTK 6 (`libwebkitgtk-6.0-4` on Debian/Ubuntu).

On a Mac, the easiest way is to run this in Terminal. It puts IBConverter in your Applications folder:

```bash
curl -fsSL -o /tmp/IBConverter.zip https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-macos.zip && ditto -x -k /tmp/IBConverter.zip /Applications
```

You can also download `IBConverter-macos.zip` in your browser and drag `IBConverter.app` into Applications. IBConverter isn't notarized by Apple, so macOS blocks a browser download the first time you open it. To get past that, go to **System Settings > Privacy & Security** and click **Open Anyway**. macOS doesn't check files downloaded with `curl`, which is why the Terminal way skips this.

For the command line version on a Mac, use `curl` the same way:

```bash
curl -fsSL -o ibconverter https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-macos-cli && chmod +x ibconverter
```

The builds ending in `-cli` don't have the GUI. They're for servers, and for scripts on Windows, since the regular Windows build doesn't make the terminal wait for it to finish.

## Using it

Open IBConverter and drop your ban file onto the window. You can also click **Open File...** or paste the file's contents into the left side. The converted file shows up on the right. Click **Save indefbans.yml...** and save it to your server's `plugins/Plex` folder.

If you'd rather use the command line:

```bash
IBConverter indefinitebans.yml
```

That writes `indefbans.yml` to the current folder. Run `IBConverter --help` to see the other options.

## What gets changed

Plex is stricter than TotalFreedomMod about some things, so a few entries might not come through exactly as they were. IBConverter lists anything it changed or skipped under **Warnings**, so you can check them.

- Each ban is labeled with the player's name. Turn on **Numeric labels** (`--numeric-labels`) if you want `0`, `1`, `2`, and so on.
- Old wildcard IPs like `192.0.*` become `192.0.*.*`, which is the form Plex accepts.
- UUIDs and IPs that Plex can't read are skipped. Use **Keep invalid IPs** (`--keep-invalid-ips`) if you want to keep the IPs anyway.
- Some forks let bans expire. Plex's indefinite bans don't expire, so bans that have already run out are left out unless you turn on **Include expired** (`--include-expired`). The rest are converted as permanent.

## Building it yourself

You'll need [Go](https://go.dev/dl/) 1.26 or newer. On Windows, that's all. The GUI uses [Wails](https://wails.io/), which needs a few more things on macOS and Linux:

- **macOS:** `xcode-select --install`
- **Linux (Debian/Ubuntu):** `sudo apt install gcc libgtk-4-dev libwebkitgtk-6.0-dev`

Then build it:

```bash
go tool task build
```

The binary ends up in `dist/`. On a Mac, `go tool task build:app` builds `IBConverter.app` with its icon instead. If you only want the command line version, `go tool task build:cli` builds it without any of the extra dependencies. Run `go tool task` to see the other tasks.

## License

GPL-3.0. See [LICENSE](LICENSE).
