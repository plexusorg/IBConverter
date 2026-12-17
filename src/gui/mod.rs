//! The window: a web view showing frontend/, which calls into Service.

mod platform;
mod service;

use std::borrow::Cow;
use std::path::PathBuf;
use std::sync::{Arc, Mutex};

use serde::Deserialize;
use serde_json::{json, Value};
use tao::dpi::{LogicalPosition, LogicalSize};
use tao::event::{Event, WindowEvent};
use tao::event_loop::{ControlFlow, EventLoopBuilder, EventLoopProxy};
use tao::window::{Icon, Window, WindowBuilder};
use wry::http::{header::CONTENT_TYPE, Response};
use wry::{DragDropEvent, WebViewBuilder};

#[cfg(windows)]
pub use platform::attach_console;
use service::Service;

/// Something for the event loop to do.
enum Task {
    /// A call from the page: {id, method, args}.
    Call(String),
    /// Run this script in the page.
    Script(String),
    Show,
}

#[derive(Deserialize)]
struct Call {
    id: u64,
    method: String,
    #[serde(default)]
    args: Vec<Value>,
}

/// Opens the window and runs until it's closed. version is the version as people see it.
pub fn run(version: &str) -> Result<(), String> {
    platform::ensure_webview()?;
    let event_loop = EventLoopBuilder::<Task>::with_user_event().build();
    let proxy = event_loop.create_proxy();
    let window = WindowBuilder::new()
        .with_title(format!("IBConverter {version}"))
        .with_min_inner_size(LogicalSize::new(720, 480))
        .with_visible(false)
        .with_transparent(cfg!(windows)) // Windows 11's Mica shows through the page
        .with_window_icon(icon())
        .build(&event_loop)
        .map_err(|e| e.to_string())?;
    fit_to_screen(&window);

    let drop_proxy = proxy.clone();
    let ipc_proxy = proxy.clone();
    let builder = WebViewBuilder::new()
        .with_custom_protocol("ibc".into(), |_, req| asset(req.uri().path()))
        .with_url(if cfg!(windows) { "http://ibc.localhost/" } else { "ibc://localhost/" })
        .with_transparent(cfg!(windows))
        .with_ipc_handler(move |req| {
            let _ = ipc_proxy.send_event(Task::Call(req.into_body()));
        })
        .with_drag_drop_handler(move |e| {
            let msg = match e {
                DragDropEvent::Enter { .. } => json!({"id": 0, "method": "Drag", "args": [true]}),
                DragDropEvent::Leave => json!({"id": 0, "method": "Drag", "args": [false]}),
                DragDropEvent::Drop { paths, .. } => json!({"id": 0, "method": "Drop", "args": [paths]}),
                DragDropEvent::Over { .. } => return true,
                _ => return true,
            };
            let _ = drop_proxy.send_event(Task::Call(msg.to_string()));
            true
        });
    #[cfg(target_os = "linux")]
    let webview = {
        use tao::platform::unix::WindowExtUnix;
        use wry::WebViewBuilderExtUnix;
        builder.build_gtk(window.default_vbox().ok_or("no GTK container")?)
    };
    #[cfg(not(target_os = "linux"))]
    let webview = builder.build(&window);
    let webview = webview.map_err(|e| e.to_string())?;
    platform::apply_backdrop(&window);

    // Show the window once the page is ready, or after a few seconds whatever happens.
    let show_proxy = proxy.clone();
    std::thread::spawn(move || {
        std::thread::sleep(std::time::Duration::from_secs(3));
        let _ = show_proxy.send_event(Task::Show);
    });

    let svc = Arc::new(Mutex::new(Service::default()));
    let mut app = App { proxy, svc, last_dir: None, clipboard: None };
    event_loop.run(move |event, _, flow| {
        *flow = ControlFlow::Wait;
        match event {
            Event::WindowEvent { event: WindowEvent::CloseRequested, .. } => {
                app.svc.lock().unwrap().clear(); // deletes any temporary files
                *flow = ControlFlow::Exit;
            }
            Event::UserEvent(Task::Show) => window.set_visible(true),
            Event::UserEvent(Task::Script(js)) => {
                let _ = webview.evaluate_script(&js);
            }
            Event::UserEvent(Task::Call(msg)) => {
                if let Ok(call) = serde_json::from_str::<Call>(&msg) {
                    app.call(call, &window);
                }
            }
            _ => {}
        }
    })
}

struct App {
    proxy: EventLoopProxy<Task>,
    svc: Arc<Mutex<Service>>,
    last_dir: Option<PathBuf>,
    clipboard: Option<arboard::Clipboard>,
}

impl App {
    /// Handles a call from the page. Dialogs run here, on the main thread, and anything that can
    /// take a while runs on another thread so the window stays responsive.
    fn call(&mut self, c: Call, window: &Window) {
        let arg = |i: usize| c.args.get(i).cloned().unwrap_or(Value::Null);
        let id = c.id;
        match c.method.as_str() {
            "Ready" => {
                let _ = self.proxy.send_event(Task::Show);
                self.reply(id, Ok(Value::Null));
            }
            "Drag" => self.emit("drag", arg(0)),
            "Drop" => {
                if let Some(path) = arg(0).get(0).and_then(Value::as_str) {
                    self.load(PathBuf::from(path), None);
                }
            }
            "AccentColor" => self.reply(id, Ok(json!(platform::accent_color()))),
            "Convert" => {
                let text = arg(0).as_str().unwrap_or_default().to_owned();
                let opts = serde_json::from_value(arg(1)).unwrap_or_default();
                self.work(id, move |s| Ok(json!(s.convert_text(text, opts))));
            }
            "SetOptions" => {
                let opts = serde_json::from_value(arg(0)).unwrap_or_default();
                self.work(id, move |s| Ok(json!(s.set_options(opts))));
            }
            "Clear" => self.work(id, |s| Ok(json!(s.clear()))),
            "GetLines" => {
                let (pane, start, count) = (arg(0).as_str().unwrap_or_default().to_owned(), arg(1).as_u64().unwrap_or(0), arg(2).as_u64().unwrap_or(0));
                self.work(id, move |s| Ok(json!(s.get_lines(&pane, start as usize, count as usize))));
            }
            "OpenFile" => {
                match platform::file_dialog(window, self.last_dir.as_deref(), None, &[("Ban files", &["yml", "yaml", "json"]), ("All files", &["*"])]) {
                    Some(path) => self.load(path, Some(id)),
                    None => self.reply(id, Ok(Value::Null)),
                }
            }
            "SaveFile" => {
                if !self.svc.lock().unwrap().has_output() {
                    return self.reply(id, Ok(json!("")));
                }
                let svc = self.svc.clone();
                let res = self.save_dialog(window, "indefbans.yml", "YAML files", &["yml", "yaml"], |p| svc.lock().unwrap().save_output(p).map_err(|e| e.to_string()));
                self.reply(id, res);
            }
            "SaveWarningsLog" => {
                let svc = self.svc.clone();
                let mut s = svc.lock().unwrap();
                let name = crate::convert::warnings_log_name(&s.name);
                let res = match s.warnings_log() {
                    Ok(Some(log)) => self.save_dialog(window, &name, "Log files", &["log", "txt"], |p| std::fs::copy(&log, p).map(|_| ()).map_err(|e| e.to_string())),
                    Ok(None) => Ok(json!("")),
                    Err(e) => Err(e),
                };
                drop(s);
                self.reply(id, res);
            }
            "OpenWarningsLog" => self.work(id, |s| {
                if let Some(path) = s.warnings_log()? {
                    platform::open(&path);
                }
                Ok(Value::Null)
            }),
            "CopyOutput" => {
                let output = self.svc.lock().unwrap().output().map_err(|e| e.to_string());
                if self.clipboard.is_none() {
                    self.clipboard = arboard::Clipboard::new().ok();
                }
                let res = match (&mut self.clipboard, output) {
                    (_, Err(e)) => Err(e),
                    (Some(c), Ok(b)) => c.set_text(String::from_utf8_lossy(&b)).map(|_| Value::Null).map_err(|e| e.to_string()),
                    (None, _) => Err("the clipboard isn't available".into()),
                };
                self.reply(id, res);
            }
            _ => self.reply(id, Err(format!("unknown method {}", c.method))),
        }
    }

    /// Asks where to save a file and saves it there with write, returning the file's name, or ""
    /// if the dialog was cancelled.
    fn save_dialog(&mut self, window: &Window, name: &str, filter: &str, ext: &[&str], write: impl FnOnce(&PathBuf) -> Result<(), String>) -> Result<Value, String> {
        let Some(path) = platform::file_dialog(window, self.last_dir.as_deref(), Some(name), &[(filter, ext)]) else { return Ok(json!("")) };
        write(&path)?;
        self.last_dir = path.parent().map(PathBuf::from);
        Ok(json!(path.file_name().map(|n| n.to_string_lossy()).unwrap_or_default()))
    }

    /// Loads a file, answering call id, or sending a file-loaded event if it was dropped.
    fn load(&mut self, path: PathBuf, id: Option<u64>) {
        self.last_dir = path.parent().map(PathBuf::from);
        let (svc, proxy) = (self.svc.clone(), self.proxy.clone());
        std::thread::spawn(move || {
            let res = svc.lock().unwrap().load(&path).map(|v| json!(v));
            let js = match (id, res) {
                (Some(id), res) => reply_js(id, res),
                (None, Ok(v)) => emit_js("file-loaded", v),
                (None, Err(e)) => emit_js("load-error", json!(e)),
            };
            let _ = proxy.send_event(Task::Script(js));
        });
    }

    /// Runs f on another thread with the service, and answers call id with what it returns.
    fn work(&self, id: u64, f: impl FnOnce(&mut Service) -> Result<Value, String> + Send + 'static) {
        let (svc, proxy) = (self.svc.clone(), self.proxy.clone());
        std::thread::spawn(move || {
            let res = f(&mut svc.lock().unwrap());
            let _ = proxy.send_event(Task::Script(reply_js(id, res)));
        });
    }

    fn reply(&self, id: u64, res: Result<Value, String>) {
        let _ = self.proxy.send_event(Task::Script(reply_js(id, res)));
    }

    fn emit(&self, name: &str, data: Value) {
        let _ = self.proxy.send_event(Task::Script(emit_js(name, data)));
    }
}

fn reply_js(id: u64, res: Result<Value, String>) -> String {
    match res {
        Ok(v) => format!("window.__ibc.reply({id}, true, {v})"),
        Err(e) => format!("window.__ibc.reply({id}, false, {})", json!(e)),
    }
}

fn emit_js(name: &str, data: Value) -> String {
    format!("window.__ibc.emit({}, {data})", json!(name))
}

/// Serves the page's files, which are built into the program.
fn asset(path: &str) -> Response<Cow<'static, [u8]>> {
    let (body, kind): (&'static [u8], _) = match path {
        "/" | "/index.html" => (include_bytes!("../../frontend/index.html"), "text/html"),
        "/app.js" => (include_bytes!("../../frontend/app.js"), "text/javascript"),
        "/style.css" => (include_bytes!("../../frontend/style.css"), "text/css"),
        _ => (b"", "text/plain"),
    };
    let status = if body.is_empty() { 404 } else { 200 };
    Response::builder().status(status).header(CONTENT_TYPE, kind).body(Cow::Borrowed(body)).unwrap()
}

fn icon() -> Option<Icon> {
    let mut reader = png::Decoder::new(std::io::Cursor::new(include_bytes!("../../assets/icon.png"))).read_info().ok()?;
    let mut buf = vec![0; reader.output_buffer_size()?];
    let info = reader.next_frame(&mut buf).ok()?;
    Icon::from_rgba(buf[..info.buffer_size()].to_vec(), info.width, info.height).ok()
}

/// Makes the window wide enough for both panes to show the longest line of the Plex header
/// without wrapping, as long as the screen has room for it, and centers it.
fn fit_to_screen(window: &Window) {
    let Some(m) = window.primary_monitor() else { return };
    let screen: LogicalSize<f64> = m.size().to_logical(m.scale_factor());
    let pos: LogicalPosition<f64> = m.position().to_logical(m.scale_factor());
    let size = LogicalSize::new((screen.width * 0.9).min(1480.0), (screen.height * 0.85).min(900.0));
    window.set_inner_size(size);
    window.set_outer_position(LogicalPosition::new(pos.x + (screen.width - size.width) / 2.0, pos.y + (screen.height - size.height) / 2.0));
}
