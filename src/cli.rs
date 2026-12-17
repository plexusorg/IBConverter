//! The command line.

use std::fs::{self, File};
use std::io::{self, IsTerminal, Seek, Write};
use std::path::{Path, PathBuf};

use crate::convert::{self, Options, Report, WarningLog};

/// The version, set at build time: a release's tag ("v1.0.0"), "canary" for a CI build of master,
/// or "dev" for a local build.
pub struct Version {
    pub version: &'static str,
    pub commit: &'static str,
    pub date: &'static str,
}

impl Version {
    /// The version as people see it: "v1.0.0", "Canary 0bde696", or "Dev".
    pub fn name(&self) -> String {
        match self.version {
            "" | "dev" => "Dev".into(),
            "canary" if self.commit.is_empty() || self.commit == "none" => "Canary".into(),
            "canary" => format!("Canary {}", self.commit),
            v => v.into(),
        }
    }
}

impl std::fmt::Display for Version {
    fn fmt(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
        write!(f, "IBConverter {}", self.name())?;
        if !self.date.is_empty() && self.date != "unknown" {
            write!(f, ", built {}", self.date)?;
        }
        Ok(())
    }
}

/// Opens the GUI, given the version as people see it.
pub type Gui = fn(&str) -> Result<(), String>;

/// How many warnings the summary lists. A huge file can have hundreds of thousands, and nobody
/// reads past the first screenful.
const MAX_SHOWN_WARNINGS: usize = 50;

#[derive(Default)]
struct Config {
    input: Option<String>,
    output: Option<String>,
    warnings_log: Option<String>,
    to_stdout: bool,
    force: bool,
    quiet: bool,
    opts: Options,
}

/// Runs the command line and returns the exit code. With no arguments, it converts stdin to
/// stdout if something is piped in, and otherwise opens the GUI.
pub fn run(args: Vec<String>, ver: &Version, gui: Option<Gui>) -> i32 {
    let open_gui = |gui: Option<Gui>| match gui {
        None => {
            error("this build doesn't include the GUI");
            1
        }
        Some(gui) => match gui(&ver.name()) {
            Ok(()) => 0,
            Err(e) => {
                error(&format!("couldn't open the GUI: {e}"));
                1
            }
        },
    };
    if args.is_empty() {
        if stdin_piped() {
            return convert(Config { input: Some("-".into()), to_stdout: true, ..Config::default() });
        }
        if gui.is_some() {
            return open_gui(gui);
        }
        usage(&mut io::stderr(), ver);
        return 1;
    }

    let mut cfg = Config::default();
    let (mut help, mut version, mut want_gui) = (false, false, false);
    let mut positional = Vec::new();
    let mut args = args.into_iter();
    while let Some(arg) = args.next() {
        if arg == "--" {
            positional.extend(args.by_ref());
            break;
        }
        let Some(flag) = arg.strip_prefix("--").or_else(|| arg.strip_prefix('-')).filter(|f| !f.is_empty()) else {
            positional.push(arg);
            continue;
        };
        let (name, value) = match flag.split_once('=') {
            Some((n, v)) => (n, Some(v.to_owned())),
            None => (flag, None),
        };
        let mut string = |dst: &mut Option<String>| match value.clone().or_else(|| args.next()) {
            Some(v) => {
                *dst = Some(v);
                Ok(())
            }
            None => Err(format!("flag needs an argument: -{name}")),
        };
        let bool_value = match value.as_deref() {
            None | Some("true" | "1" | "t" | "T" | "TRUE" | "True") => Ok(true),
            Some("false" | "0" | "f" | "F" | "FALSE" | "False") => Ok(false),
            Some(v) => Err(format!("invalid boolean value {v:?} for -{name}")),
        };
        let res = match name {
            "i" | "input" => string(&mut cfg.input),
            "o" | "output" => string(&mut cfg.output),
            "warnings-log" => string(&mut cfg.warnings_log),
            _ => bool_value.and_then(|v| {
                *match name {
                    "stdout" => &mut cfg.to_stdout,
                    "f" | "force" => &mut cfg.force,
                    "numeric-labels" => &mut cfg.opts.numeric_labels,
                    "include-expired" => &mut cfg.opts.include_expired,
                    "keep-invalid-ips" => &mut cfg.opts.keep_invalid_ips,
                    "no-header" => &mut cfg.opts.no_header,
                    "q" | "quiet" => &mut cfg.quiet,
                    "gui" => &mut want_gui,
                    "v" | "version" => &mut version,
                    "h" | "help" => &mut help,
                    _ => return Err(format!("flag provided but not defined: -{name}")),
                } = v;
                Ok(())
            }),
        };
        if let Err(e) = res {
            error(&e);
            hint();
            return 2;
        }
    }

    if help {
        usage(&mut io::stdout(), ver);
        return 0;
    }
    if version {
        println!("{ver}");
        return 0;
    }
    if want_gui {
        return open_gui(gui);
    }

    let mut positional = positional.into_iter();
    if cfg.input.is_none() {
        cfg.input = positional.next();
    }
    if cfg.output.is_none() {
        cfg.output = positional.next();
    }
    let extra: Vec<String> = positional.collect();
    if !extra.is_empty() {
        error(&format!("unexpected extra arguments: {}", extra.join(" ")));
        hint();
        return 2;
    }
    if cfg.input.is_none() {
        if !stdin_piped() {
            error("no input file given. Pass a file, '-' for stdin, or --gui.");
            hint();
            return 2;
        }
        cfg.input = Some("-".into());
        cfg.to_stdout |= cfg.output.is_none();
    }
    if cfg.output.as_deref() == Some("-") {
        cfg.to_stdout = true;
    }
    if cfg.output.is_none() && !cfg.to_stdout {
        if cfg.input.as_deref() == Some("-") {
            cfg.to_stdout = true;
        } else {
            cfg.output = Some("indefbans.yml".into());
        }
    }
    convert(cfg)
}

fn convert(cfg: Config) -> i32 {
    match try_convert(&cfg) {
        Ok(()) => 0,
        Err(e) => {
            error(&e);
            1
        }
    }
}

fn try_convert(cfg: &Config) -> Result<(), String> {
    let input_path = cfg.input.as_deref().unwrap_or("-");
    let output_path = cfg.output.as_deref().unwrap_or("indefbans.yml");
    if !cfg.to_stdout && !cfg.force && input_path != "-" && same_file(Path::new(input_path), Path::new(output_path)) {
        return Err(format!("{output_path:?} is the input file; pick a different output path with -o, or pass --force to overwrite it"));
    }
    // The file is read a batch at a time. Stdin is saved to a temporary file first, since a few
    // files have to be read twice.
    // (The copy is deleted after input is closed, since bindings drop last to first.)
    let (_stdin_copy, mut input) = if input_path == "-" {
        let cant = |e: io::Error| format!("couldn't read stdin: {}", os_error(&e));
        let tmp = TempFile(std::env::temp_dir().join(format!("ibconverter-stdin-{}.tmp", std::process::id())));
        let mut f = fs::OpenOptions::new().read(true).write(true).create_new(true).open(&tmp.0).map_err(cant)?;
        io::copy(&mut io::stdin().lock(), &mut f).and_then(|_| f.rewind()).map_err(cant)?;
        (Some(tmp), f)
    } else {
        (None, File::open(input_path).map_err(|e| format!("couldn't read {input_path}: {}", os_error(&e)))?)
    };

    // Warnings go to a log file once there are more than the summary shows, or from the first
    // with --warnings-log.
    let mut log = match (&cfg.warnings_log, cfg.quiet) {
        (Some(p), _) => Some(WarningLog::new(p.into(), 0)),
        (None, true) => None,
        (None, false) if cfg.to_stdout => Some(WarningLog::new(std::env::temp_dir().join("ibconverter-warnings.log"), MAX_SHOWN_WARNINGS)),
        (None, false) => Some(WarningLog::new(Path::new(output_path).with_file_name(convert::warnings_log_name(output_path)), MAX_SHOWN_WARNINGS)),
    };

    let report = if cfg.to_stdout {
        convert::convert(&mut input, &mut io::stdout(), &cfg.opts, MAX_SHOWN_WARNINGS, &mut log)?
    } else {
        // Write a temporary file and rename it, so a failed conversion leaves no half-written file.
        let out = Path::new(output_path);
        let dir = out.parent().filter(|d| !d.as_os_str().is_empty()).unwrap_or(Path::new("."));
        fs::create_dir_all(dir).map_err(|e| format!("couldn't create {}: {}", dir.display(), os_error(&e)))?;
        let tmp = TempFile(dir.join(format!(".ibconverter-{}.tmp", std::process::id())));
        let cant_write = |e: io::Error| format!("couldn't write {output_path}: {}", os_error(&e));
        let mut file = File::create(&tmp.0).map_err(cant_write)?;
        let report = convert::convert(&mut input, &mut file, &cfg.opts, MAX_SHOWN_WARNINGS, &mut log)?;
        // Close both first, so --force can replace the input on Windows.
        drop((file, input));
        fs::rename(&tmp.0, out).map_err(cant_write)?;
        std::mem::forget(tmp);
        report
    };

    let (log_path, log_err) = match log.map(|l| l.finish(&report)) {
        Some(Ok(p)) => (p, None),
        Some(Err(e)) => (None, Some(e)),
        None => (None, None),
    };
    if !cfg.quiet {
        // With the YAML on stdout, the summary goes to stderr to stay out of it.
        let res = if cfg.to_stdout {
            summary(&mut io::stderr(), &report, None, log_path.as_deref(), log_err.as_ref())
        } else {
            summary(&mut io::stdout(), &report, Some(output_path), log_path.as_deref(), log_err.as_ref())
        };
        res.map_err(|e| e.to_string())?;
    } else if let Some(e) = log_err {
        error(&format!("couldn't save the warnings: {}", os_error(&e)));
    }
    Ok(())
}

/// Deletes the file when dropped.
struct TempFile(PathBuf);

impl Drop for TempFile {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.0);
    }
}

fn summary(w: &mut dyn StyledWrite, r: &Report, saved_to: Option<&str>, log: Option<&Path>, log_err: Option<&io::Error>) -> io::Result<()> {
    let st = w.style();
    let row = |w: &mut dyn StyledWrite, label: &str, value: &str| writeln!(w, "{}  {value}", st.gray(&format!("{label:<9}")));
    row(w, "Format", r.format.name())?;
    row(w, "Converted", &r.stats.summary())?;
    if r.stats.skipped_expired > 0 {
        row(w, "Skipped", &(convert::plural(r.stats.skipped_expired, "expired ban", "expired bans") + &st.gray(" (--include-expired keeps them)")))?;
    }
    if let Some(p) = saved_to {
        row(w, "Saved to", &st.green(p))?;
    }
    if let Some(p) = log {
        row(w, "Warnings", &st.yellow(&p.display().to_string()))?;
    }
    if r.warning_count == 0 {
        return Ok(());
    }
    writeln!(w, "\n{}", st.yellow(&convert::plural(r.warning_count, "warning", "warnings")))?;
    let width = r.warnings.iter().map(|w| w.entry.chars().count()).max().unwrap_or(0).min(24);
    for warn in &r.warnings {
        let pad = width.saturating_sub(warn.entry.chars().count());
        writeln!(w, "  {}{}  {}", st.cyan(&warn.entry), " ".repeat(pad), warn.message)?;
    }
    if r.warning_count > r.warnings.len() {
        writeln!(w, "  {}", st.gray(&format!("...and {} more", convert::count(r.warning_count - r.warnings.len()))))?;
    }
    if let Some(e) = log_err {
        writeln!(w, "  {}", st.red(&format!("couldn't save the warnings: {}", os_error(e))))?;
    }
    Ok(())
}

fn error(msg: &str) {
    let mut e = io::stderr();
    let _ = writeln!(e, "{} {msg}", e.style().red("Error:"));
}

fn hint() {
    let mut e = io::stderr();
    let _ = writeln!(e, "{}", e.style().gray("Run IBConverter --help to see how to use it."));
}

fn usage(w: &mut dyn StyledWrite, ver: &Version) {
    let st = w.style();
    let full = ver.to_string();
    let (name, details) = full.split_once(' ').unwrap_or((&full, ""));
    let mut text = format!(
        "{} {}\nConverts a TotalFreedomMod ban file to Plex's indefbans.yml.\n\n\
         Works with permban.yml, permbans.yml, indefinitebans.yml, and permbans.json\n\
         from TotalFreedomMod and its forks. The format is detected automatically.\n",
        st.red(name),
        st.gray(details)
    );
    let mut table = |title: &str, rows: &[(&str, &str)]| {
        text += &format!("\n{}\n", st.bold(title));
        let width = rows.iter().map(|r| r.0.len()).max().unwrap_or(0);
        for (a, b) in rows {
            text += &format!("  {}{}  {b}\n", st.cyan(a), " ".repeat(width - a.len()));
        }
    };
    table("Usage:", &[
        ("IBConverter", "Open the GUI (or convert stdin if it's piped)"),
        ("IBConverter [flags] <input> [output]", "Convert a file"),
        ("IBConverter --gui", "Open the GUI"),
    ]);
    table("Flags:", &[
        ("-i, --input <path>", "Input file, or '-' for stdin"),
        ("-o, --output <path>", "Output file, or '-' for stdout (default: indefbans.yml)"),
        ("    --stdout", "Write the result to stdout"),
        ("-f, --force", "Allow the output to overwrite the input file"),
        ("    --numeric-labels", "Label bans 0, 1, 2, ... instead of by username"),
        ("    --include-expired", "Keep bans that have already expired"),
        ("    --keep-invalid-ips", "Keep IPs that Plex can't read instead of skipping them"),
        ("    --no-header", "Leave out the comment block at the top of the file"),
        ("    --warnings-log <path>", "Save every warning to a file (done for you when there are over 50)"),
        ("-q, --quiet", "Don't print the summary or warnings"),
        ("    --gui", "Open the GUI"),
        ("-v, --version", "Print the version"),
        ("-h, --help", "Show this help"),
    ]);
    text += &format!("\n{}\n", st.bold("Examples:"));
    for e in ["IBConverter indefinitebans.yml", "IBConverter -o plugins/Plex/indefbans.yml permbans.json", "cat permbans.yml | IBConverter > indefbans.yml"] {
        text += &format!("  {e}\n");
    }
    let _ = w.write_all(text.as_bytes());
}

/// An OS error's message without Rust's " (os error 2)", like "no such file or directory".
fn os_error(e: &io::Error) -> String {
    let s = e.to_string();
    let s = s.split(" (os error").next().unwrap_or(&s);
    let mut c = s.chars();
    c.next().map_or(String::new(), |f| f.to_lowercase().chain(c).collect())
}

fn same_file(a: &Path, b: &Path) -> bool {
    match (fs::canonicalize(a), fs::canonicalize(b)) {
        (Ok(a), Ok(b)) => a == b || same_inode(&a, &b),
        _ => false,
    }
}

#[cfg(unix)]
fn same_inode(a: &Path, b: &Path) -> bool {
    use std::os::unix::fs::MetadataExt;
    matches!((fs::metadata(a), fs::metadata(b)), (Ok(a), Ok(b)) if a.dev() == b.dev() && a.ino() == b.ino())
}

#[cfg(not(unix))]
fn same_inode(_: &Path, _: &Path) -> bool {
    false
}

/// Whether something is piped or redirected into stdin, rather than it being a terminal or
/// a device like /dev/null.
fn stdin_piped() -> bool {
    #[cfg(unix)]
    {
        use std::os::fd::AsFd;
        use std::os::unix::fs::FileTypeExt;
        let Ok(fd) = io::stdin().as_fd().try_clone_to_owned() else { return false };
        File::from(fd).metadata().is_ok_and(|m| !m.file_type().is_char_device())
    }
    #[cfg(windows)]
    {
        use std::os::windows::io::AsRawHandle;
        let h = io::stdin().as_raw_handle();
        !h.is_null() && h as isize != -1 && !io::stdin().is_terminal()
    }
}

// ---------------------------------------------------------------------------------------------
// Colors

/// Colors text with ANSI escape codes, but only for a terminal. NO_COLOR turns them off.
#[derive(Clone, Copy)]
struct Style(bool);

impl Style {
    fn wrap(self, code: &str, t: &str) -> String {
        if self.0 && !t.is_empty() { format!("\x1b[{code}m{t}\x1b[0m") } else { t.to_owned() }
    }
    fn bold(self, t: &str) -> String {
        self.wrap("1", t)
    }
    fn gray(self, t: &str) -> String {
        self.wrap("90", t)
    }
    fn red(self, t: &str) -> String {
        self.wrap("1;31", t)
    }
    fn green(self, t: &str) -> String {
        self.wrap("32", t)
    }
    fn yellow(self, t: &str) -> String {
        self.wrap("1;33", t)
    }
    fn cyan(self, t: &str) -> String {
        self.wrap("36", t)
    }
}

trait StyledWrite: Write {
    fn style(&self) -> Style;
}

impl<T: Write + IsTerminal> StyledWrite for T {
    fn style(&self) -> Style {
        let off = std::env::var_os("NO_COLOR").is_some_and(|v| !v.is_empty()) || std::env::var_os("TERM").is_some_and(|t| t == "dumb");
        Style(!off && self.is_terminal() && enable_vt())
    }
}

/// Turns on the escape code support colors need in Windows consoles.
#[cfg(windows)]
fn enable_vt() -> bool {
    use windows_sys::Win32::System::Console::*;
    unsafe {
        [STD_OUTPUT_HANDLE, STD_ERROR_HANDLE].iter().all(|&h| {
            let h = GetStdHandle(h);
            let mut mode = 0;
            GetConsoleMode(h, &mut mode) != 0 && SetConsoleMode(h, mode | ENABLE_VIRTUAL_TERMINAL_PROCESSING) != 0
        })
    }
}

#[cfg(not(windows))]
fn enable_vt() -> bool {
    true
}
