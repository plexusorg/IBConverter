<p align="center"><img src="assets/logo.png" width="180" alt="IBConverter logo"></p>

# IBConverter

Moving from TotalFreedomMod to Plex? IBConverter turns your old ban list into a ban file Plex can use.

## Download

| Your computer | Download this |
| --- | --- |
| Windows | [IBConverter-Windows.exe](https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-Windows.exe) |
| Mac | [IBConverter-Mac.zip](https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-Mac.zip) |
| Linux | [IBConverter-Linux](https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-Linux) |

Have a computer with an ARM chip, like a Snapdragon laptop or a Raspberry Pi? Get the ARM version from the [downloads page](https://github.com/plexusorg/IBConverter/releases/latest).

## Opening it for the first time

**Windows:** the first time you open it, Windows may say **Windows protected your PC**. Click **More info**, then **Run anyway**.

**Mac:** the easiest way is to paste this into Terminal. It downloads IBConverter and puts it in your Applications folder, ready to open:

```bash
curl -fsSL -o /tmp/IBConverter.zip https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-Mac.zip && ditto -x -k /tmp/IBConverter.zip /Applications
```

If you're wary of pasting in a command that downloads something, you can install it by hand. Download [IBConverter-Mac.zip](https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-Mac.zip), open it, and drag **IBConverter** into your **Applications** folder. Your Mac won't open it the first time, so you'll need to allow it once. Either run `xattr -cr /Applications/IBConverter.app` in Terminal, or open IBConverter, then go to **System Settings** > **Privacy & Security**, scroll down to **Security**, and click **Open Anyway**. Open IBConverter again and click **Open Anyway**.

### Why the warning?

The warning can look scary, but it only means IBConverter isn't code signed, which is expensive. You can still check exactly where your copy came from. Every download is built by GitHub Actions straight from the public source code in this repository, and the releases are immutable, so their files can't be changed after they're published. To check a file you downloaded, install the [GitHub CLI](https://cli.github.com/) and run:

```bash
gh attestation verify IBConverter-Windows.exe -R plexusorg/IBConverter
```

It confirms that the file was built by this repository's release workflow, and from which commit.

## How to use it

1. Open IBConverter.
2. Drag your old ban file onto the window. It's in your server's `plugins/TotalFreedomMod` folder, and it's called `indefinitebans.yml`, `permbans.yml`, `permban.yml`, or `permbans.json`.
3. Click **Save indefbans.yml...** and save it in your server's `plugins/Plex` folder.

If Plex can't use something in your list, IBConverter fixes it or leaves it out, and shows you what it did under **Warnings**.

## Problems?

- **Nothing opens on Windows 10:** install Microsoft's [WebView2](https://developer.microsoft.com/microsoft-edge/webview2/), then try again. Windows 11 already has it.
- **Nothing opens on Linux:** install WebKitGTK 6. On Debian or Ubuntu, that's `sudo apt install libwebkitgtk-6.0-4`.

## Running it on a server

If your server has no screen, use the command line version. On a Linux server:

```bash
curl -fsSLo ibconverter https://github.com/plexusorg/IBConverter/releases/latest/download/IBConverter-CLI-Linux
chmod +x ibconverter
./ibconverter plugins/TotalFreedomMod/indefinitebans.yml
```

That saves `indefbans.yml` in the folder you ran it from. Run `./ibconverter --help` to see the options. There are command line versions for Windows and Mac too, on the [downloads page](https://github.com/plexusorg/IBConverter/releases/latest).

<details>
<summary>Building it yourself</summary>

You'll need [Go](https://go.dev/dl/) 1.26 or newer. That's all on Windows. On a Mac, also run `xcode-select --install`. On Debian or Ubuntu, also run `sudo apt install gcc libgtk-4-dev libwebkitgtk-6.0-dev`.

Then run `go tool task build`. The app ends up in `dist/`. On a Mac, `go tool task build:app` builds `IBConverter.app`. `go tool task build:cli` builds just the command line version, and needs only Go. Run `go tool task` to see the rest.

</details>

## License

GPL-3.0. See [LICENSE](LICENSE).
