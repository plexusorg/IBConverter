// The GUI build doesn't open a console window when double-clicked on Windows.
#![cfg_attr(all(windows, feature = "gui"), windows_subsystem = "windows")]

#[global_allocator]
static ALLOC: mimalloc::MiMalloc = mimalloc::MiMalloc;

mod cli;
mod convert;
#[cfg(feature = "gui")]
mod gui;

fn main() {
    #[cfg(all(windows, feature = "gui"))]
    gui::attach_console();
    let version = cli::Version {
        version: option_env!("IBC_VERSION").unwrap_or("dev"),
        commit: option_env!("IBC_COMMIT").unwrap_or("none"),
        date: option_env!("IBC_DATE").unwrap_or("unknown"),
    };
    // macOS can pass a -psn_ process serial number to apps that Finder opens.
    let args = std::env::args().skip(1).filter(|a| !a.starts_with("-psn_")).collect();
    #[cfg(feature = "gui")]
    let gui = Some(gui::run as cli::Gui);
    #[cfg(not(feature = "gui"))]
    let gui = None;
    std::process::exit(cli::run(args, &version, gui));
}
