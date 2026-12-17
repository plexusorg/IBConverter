//! What differs between Windows, macOS, and Linux.

use std::path::Path;
use std::process::Command;

/// Opens a file in the app the system uses for it.
pub fn open(path: &Path) {
    let program = if cfg!(windows) { "explorer" } else if cfg!(target_os = "macos") { "open" } else { "xdg-open" };
    let _ = Command::new(program).arg(path).spawn();
}

/// The system accent color as a CSS color, or "" to keep the page's own.
pub fn accent_color() -> String {
    #[cfg(windows)]
    {
        use windows_sys::Win32::System::Registry::{RegGetValueW, HKEY_CURRENT_USER, RRF_RT_REG_DWORD};
        let key: Vec<u16> = "Software\\Microsoft\\Windows\\DWM\0".encode_utf16().collect();
        let value: Vec<u16> = "AccentColor\0".encode_utf16().collect();
        let (mut abgr, mut size) = (0u32, 4u32);
        let ok = unsafe { RegGetValueW(HKEY_CURRENT_USER, key.as_ptr(), value.as_ptr(), RRF_RT_REG_DWORD, std::ptr::null_mut(), (&raw mut abgr).cast(), &mut size) } == 0;
        if ok { format!("#{:02x}{:02x}{:02x}", abgr & 0xff, (abgr >> 8) & 0xff, (abgr >> 16) & 0xff) } else { String::new() }
    }
    #[cfg(target_os = "macos")]
    {
        let out = Command::new("defaults").args(["read", "-g", "AppleAccentColor"]).output();
        let n = out.ok().and_then(|o| String::from_utf8(o.stdout).ok()).and_then(|s| s.trim().parse::<i32>().ok());
        match n {
            Some(-1) => "#8e8e93",
            Some(0) => "#ff3b30",
            Some(1) => "#ff9500",
            Some(2) => "#ffcc00",
            Some(3) => "#28cd41",
            Some(5) => "#af52de",
            Some(6) => "#ff2d55",
            _ => "#007aff",
        }
        .into()
    }
    #[cfg(not(any(windows, target_os = "macos")))]
    String::new()
}

/// Shows Windows 11's Mica material behind the page.
pub fn apply_backdrop(_window: &tao::window::Window) {
    #[cfg(windows)]
    let _ = window_vibrancy::apply_mica(_window, None);
}

/// Lets the GUI build (which Windows starts without a console, so double-clicking it doesn't open
/// one) still print to the terminal it was started from. Streams already redirected to a file or
/// pipe are left alone.
#[cfg(windows)]
pub fn attach_console() {
    use windows_sys::Win32::Foundation::{GENERIC_READ, GENERIC_WRITE, INVALID_HANDLE_VALUE};
    use windows_sys::Win32::Storage::FileSystem::{CreateFileW, FILE_SHARE_READ, FILE_SHARE_WRITE, OPEN_EXISTING};
    use windows_sys::Win32::System::Console::{AttachConsole, GetStdHandle, SetStdHandle, ATTACH_PARENT_PROCESS, STD_ERROR_HANDLE, STD_INPUT_HANDLE, STD_OUTPUT_HANDLE};
    unsafe {
        if AttachConsole(ATTACH_PARENT_PROCESS) == 0 {
            return;
        }
        for (std, name, access) in [(STD_INPUT_HANDLE, "CONIN$", GENERIC_READ), (STD_OUTPUT_HANDLE, "CONOUT$", GENERIC_WRITE), (STD_ERROR_HANDLE, "CONOUT$", GENERIC_WRITE)] {
            let h = GetStdHandle(std);
            if !h.is_null() && h != INVALID_HANDLE_VALUE {
                continue;
            }
            let name: Vec<u16> = name.encode_utf16().chain([0]).collect();
            let h = CreateFileW(name.as_ptr(), GENERIC_READ | access, FILE_SHARE_READ | FILE_SHARE_WRITE, std::ptr::null(), OPEN_EXISTING, 0, std::ptr::null_mut());
            if h != INVALID_HANDLE_VALUE {
                SetStdHandle(std, h);
            }
        }
    }
}

/// Checks that WebView2, which draws the window, is installed, and offers to install it if not.
#[cfg(windows)]
pub fn ensure_webview() -> Result<(), String> {
    use windows_sys::Win32::UI::WindowsAndMessaging::{IDYES, MB_ICONERROR, MB_ICONINFORMATION, MB_YESNO};
    const MANUAL: &str = "You can install it yourself from https://developer.microsoft.com/microsoft-edge/webview2/";
    if wry::webview_version().is_ok() {
        return Ok(());
    }
    if message_box("IBConverter needs Microsoft WebView2 to show its window, and it isn't installed on this PC.\n\nDownload and install it from Microsoft now?", MB_YESNO | MB_ICONINFORMATION) != IDYES {
        return Err("Microsoft WebView2 isn't installed".into());
    }
    // Microsoft's installer, which downloads and installs the current version. curl comes with
    // Windows 10 and 11.
    let setup = std::env::temp_dir().join("MicrosoftEdgeWebview2Setup.exe");
    let installed = Command::new("curl.exe")
        .args(["-fsSL", "-o"])
        .arg(&setup)
        .arg("https://go.microsoft.com/fwlink/p/?LinkId=2124703")
        .status()
        .is_ok_and(|s| s.success())
        && Command::new(&setup).status().is_ok_and(|s| s.success());
    let _ = std::fs::remove_file(&setup);
    if !installed || wry::webview_version().is_err() {
        message_box(&format!("Couldn't install WebView2. {MANUAL}"), MB_ICONERROR);
        return Err("Microsoft WebView2 isn't installed".into());
    }
    Ok(())
}

#[cfg(windows)]
fn message_box(text: &str, style: u32) -> i32 {
    use windows_sys::Win32::UI::WindowsAndMessaging::{MessageBoxW, MB_SETFOREGROUND};
    let w = |s: &str| s.encode_utf16().chain([0]).collect::<Vec<u16>>();
    unsafe { MessageBoxW(std::ptr::null_mut(), w(text).as_ptr(), w("IBConverter").as_ptr(), style | MB_SETFOREGROUND) }
}

/// Checks that there's a display to show the window on.
#[cfg(target_os = "linux")]
pub fn ensure_webview() -> Result<(), String> {
    let exe = std::env::args().next().unwrap_or_else(|| "IBConverter".into());
    gtk::init().map_err(|_| format!("there's no display to show the window on.\n\nTo convert without the window:\n  {exe} indefinitebans.yml"))
}

#[cfg(target_os = "macos")]
pub fn ensure_webview() -> Result<(), String> {
    Ok(())
}

/// A file type for a file dialog: its name and extensions.
pub type Filter<'a> = (&'a str, &'a [&'a str]);

/// Asks for a file to open (save_as None) or a place to save one (save_as the suggested name).
#[cfg(not(target_os = "linux"))]
pub fn file_dialog(window: &tao::window::Window, dir: Option<&Path>, save_as: Option<&str>, filters: &[Filter]) -> Option<std::path::PathBuf> {
    let mut d = rfd::FileDialog::new().set_parent(window);
    for (name, ext) in filters {
        d = d.add_filter(*name, ext);
    }
    if let Some(dir) = dir {
        d = d.set_directory(dir);
    }
    match save_as {
        Some(name) => d.set_file_name(name).save_file(),
        None => d.pick_file(),
    }
}

/// Asks for a file to open (save_as None) or a place to save one (save_as the suggested name).
/// On Linux this uses GTK directly, on the thread the window runs on.
#[cfg(target_os = "linux")]
pub fn file_dialog(window: &tao::window::Window, dir: Option<&Path>, save_as: Option<&str>, filters: &[Filter]) -> Option<std::path::PathBuf> {
    use gtk::prelude::*;
    use tao::platform::unix::WindowExtUnix;
    let (title, action, accept) = match save_as {
        Some(_) => ("Save", gtk::FileChooserAction::Save, "_Save"),
        None => ("Open", gtk::FileChooserAction::Open, "_Open"),
    };
    let d = gtk::FileChooserNative::new(Some(title), Some(window.gtk_window()), action, Some(accept), Some("_Cancel"));
    for (name, ext) in filters {
        let f = gtk::FileFilter::new();
        f.set_name(Some(name));
        ext.iter().for_each(|e| f.add_pattern(&format!("*.{e}")));
        d.add_filter(f);
    }
    if let Some(dir) = dir {
        d.set_current_folder(dir);
    }
    if let Some(name) = save_as {
        d.set_current_name(name);
        d.set_do_overwrite_confirmation(true);
    }
    let path = (d.run() == gtk::ResponseType::Accept).then(|| d.filename()).flatten();
    d.destroy();
    path
}
