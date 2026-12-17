## Which one do I download?

| Your computer | Download this |
| --- | --- |
| Windows | [IBConverter-Windows.exe](https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Windows.exe) |
| Mac | [IBConverter-Mac.zip](https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Mac.zip) |
| Linux | [IBConverter-Linux](https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Linux) |

If your Windows laptop has an ARM chip, like a Snapdragon, get [IBConverter-Windows-ARM.exe](https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Windows-ARM.exe) instead. On a Linux computer with an ARM chip, like a Raspberry Pi, get [IBConverter-Linux-ARM](https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Linux-ARM).

The files starting with `IBConverter-CLI` are for running it from a command line, like on a server with no screen.

### Compatibility

| Your computer | Works on |
| --- | --- |
| Windows | Windows 10 and 11, on x64 or ARM. It needs Microsoft WebView2, which Windows 11 already has. If it's missing, IBConverter offers to install it. |
| Mac | macOS 12 Monterey or newer, on Intel or Apple Silicon. |
| Linux | Any distribution with GTK 4.8 and WebKitGTK 2.40 or newer, on x64 or ARM, like Ubuntu 24.04+ and Debian 12+. |

The command line versions run on Windows 10 and 11, macOS 12 or newer, and any Linux.

### Opening it on Windows

There's nothing to install. The first time you open it, Windows may say **Windows protected your PC**. Click **More info**, then **Run anyway**.

### Installing on a Mac

The easiest way is to paste this into Terminal. It downloads IBConverter and puts it in your Applications folder, ready to open:

```bash
curl -fsSL -o /tmp/IBConverter.zip https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Mac.zip && ditto -x -k /tmp/IBConverter.zip /Applications
```

For the command line version, paste this instead:

```bash
curl -fsSL -o ibconverter https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-CLI-Mac && chmod +x ibconverter
```

If you're wary of pasting in a command that downloads something, you can install it by hand. Download [IBConverter-Mac.zip](https://github.com/plexusorg/IBConverter/releases/download/{tag}/IBConverter-Mac.zip), open it, and drag **IBConverter** into your **Applications** folder. Your Mac won't open it the first time, because IBConverter isn't notarized by Apple, so you'll need to allow it once, in one of two ways:

- Run this in Terminal, then open IBConverter as usual:

  ```bash
  xattr -cr /Applications/IBConverter.app
  ```

- Or open IBConverter once, then open **System Settings**, go to **Privacy & Security**, scroll down to **Security**, and click **Open Anyway** next to the message about IBConverter. Open IBConverter again and click **Open Anyway**.

After that, it opens like any other app.

### Why the warning?

The warning can look scary, but it only means IBConverter isn't code signed, which is expensive. You can still check exactly where your copy came from. Every file here was built by GitHub Actions straight from the public source code, and this release is immutable, so its files can't be changed. To check a file you downloaded, install the [GitHub CLI](https://cli.github.com/) and run this, with the name of your file:

```bash
gh attestation verify IBConverter-Windows.exe -R plexusorg/IBConverter
```

It confirms that the file was built by this repository's release workflow, and from which commit.
