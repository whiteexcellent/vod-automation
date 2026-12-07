#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod service;

use std::fs;
use std::io::{BufRead, BufReader, Write};
use std::net::{Ipv4Addr, Shutdown, SocketAddr, TcpListener, TcpStream};
use std::process::Command;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tauri::{
    menu::{Menu, MenuItem, PredefinedMenuItem},
    tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent},
    webview::Color,
    AppHandle, LogicalSize, Manager, RunEvent, Url, WebviewUrl, WebviewWindowBuilder, WindowEvent,
};

const MAIN_WINDOW_LABEL: &str = "main";
const TRAY_ID: &str = "vod-tray";
const INSTANCE_PORT_FILE: &str = "desktop-instance.port";
const INSTANCE_WAKE_TIMEOUT: Duration = Duration::from_millis(350);

#[cfg(target_os = "windows")]
const SINGLETON_MUTEX_NAME: &str = "Local\\com.vodautomation.studio.singleton";
#[cfg(target_os = "windows")]
const ERROR_ALREADY_EXISTS: u32 = 183;

const MENU_OPEN_MAIN: &str = "open_main";
const MENU_OPEN_MAINT: &str = "open_maintenance";
const MENU_OPEN_BROWSER: &str = "open_browser";
const MENU_QUIT_ALL: &str = "quit_all";

struct AppState {
    port: u16,
    service: Mutex<Option<service::ServiceHandle>>,
    shutting_down: AtomicBool,
}

fn main() {
    #[cfg(target_os = "windows")]
    if !acquire_singleton_mutex() {
        for _ in 0..10 {
            if try_wake_existing_instance() {
                break;
            }
            std::thread::sleep(Duration::from_millis(50));
        }
        std::process::exit(0);
    }

    let wake_target: Arc<Mutex<Option<AppHandle>>> = Arc::new(Mutex::new(None));
    let wake_pending = Arc::new(AtomicBool::new(false));
    if let Some(listener) = bind_instance_wake_listener() {
        spawn_instance_wake_server(
            listener,
            Arc::clone(&wake_target),
            Arc::clone(&wake_pending),
        );
    }

    let setup_wake_target = Arc::clone(&wake_target);
    let setup_wake_pending = Arc::clone(&wake_pending);

    let app_result = tauri::Builder::default()
        .setup(move |app| {
            let port = service::DEFAULT_PORT;
            let service_handle = service::ensure_running(port)?;

            app.manage(AppState {
                port,
                service: Mutex::new(Some(service_handle)),
                shutting_down: AtomicBool::new(false),
            });

            let base_url: Url = format!("http://127.0.0.1:{port}").parse()?;
            build_main_window(app, &base_url)?;
            build_system_tray(app)?;

            if let Ok(mut slot) = setup_wake_target.lock() {
                *slot = Some(app.handle().clone());
            }
            if setup_wake_pending.swap(false, Ordering::SeqCst) {
                show_main_window(app.handle(), None);
            }

            Ok(())
        })
        .build(tauri::generate_context!());

    match app_result {
        Ok(app) => {
            app.run(|app_handle, event| {
                if let RunEvent::Exit = event {
                    shutdown_service(app_handle);
                    cleanup_instance_port_file();
                }
            });
        }
        Err(error) => {
            cleanup_instance_port_file();
            eprintln!("VOD Automation Studio başlatılamadı: {error}");
            std::process::exit(1);
        }
    }
}

fn build_main_window(app: &tauri::App, url: &Url) -> tauri::Result<()> {
    let window = WebviewWindowBuilder::new(app, MAIN_WINDOW_LABEL, WebviewUrl::External(url.clone()))
        .title("VOD Automation Studio")
        .inner_size(1280.0, 820.0)
        .min_inner_size(960.0, 640.0)
        .background_color(Color(6, 9, 14, 255))
        .build()?;

    let app_handle = app.handle().clone();
    window.on_window_event(move |event| {
        if let WindowEvent::CloseRequested { api, .. } = event {
            if app_handle
                .state::<AppState>()
                .shutting_down
                .load(Ordering::SeqCst)
            {
                return;
            }
            api.prevent_close();
            if let Some(win) = app_handle.get_webview_window(MAIN_WINDOW_LABEL) {
                let _ = win.hide();
            }
        }
    });
    Ok(())
}

fn build_system_tray(app: &tauri::App) -> tauri::Result<()> {
    let open_main = MenuItem::with_id(app, MENU_OPEN_MAIN, "Ana Pencereyi Aç", true, None::<&str>)?;
    let open_maint = MenuItem::with_id(app, MENU_OPEN_MAINT, "Bakım Panelini Aç", true, None::<&str>)?;
    let open_browser = MenuItem::with_id(app, MENU_OPEN_BROWSER, "Tarayıcıda Aç", true, None::<&str>)?;
    let sep = PredefinedMenuItem::separator(app)?;
    let quit_all = MenuItem::with_id(app, MENU_QUIT_ALL, "Tamamen Çık", true, None::<&str>)?;
    let menu = Menu::with_items(app, &[&open_main, &open_maint, &open_browser, &sep, &quit_all])?;

    let mut builder = TrayIconBuilder::with_id(TRAY_ID)
        .menu(&menu)
        .tooltip("VOD Automation Studio")
        .show_menu_on_left_click(false)
        .on_menu_event(|app, event| match event.id.as_ref() {
            MENU_OPEN_MAIN => show_main_window(app, Some("/")),
            MENU_OPEN_MAINT => show_main_window(app, Some("/maintenance")),
            MENU_OPEN_BROWSER => {
                let port = app.state::<AppState>().port;
                open_in_browser(&format!("http://127.0.0.1:{port}"));
            }
            MENU_QUIT_ALL => {
                app.state::<AppState>()
                    .shutting_down
                    .store(true, Ordering::SeqCst);
                shutdown_service(app);
                cleanup_instance_port_file();
                app.exit(0);
            }
            _ => {}
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click {
                button: MouseButton::Left,
                button_state: MouseButtonState::Up,
                ..
            } = event
            {
                show_main_window(tray.app_handle(), None);
            }
        });

    if let Some(icon) = app.default_window_icon().cloned() {
        builder = builder.icon(icon);
    }
    builder.build(app)?;
    Ok(())
}

fn show_main_window(app: &AppHandle, path: Option<&str>) {
    if let Some(win) = app.get_webview_window(MAIN_WINDOW_LABEL) {
        if let Some(subpath) = path {
            let port = app.state::<AppState>().port;
            if let Ok(url) = format!("http://127.0.0.1:{port}{subpath}").parse::<Url>() {
                let _ = win.navigate(url);
            }
        }
        let _ = win.unminimize();
        let _ = win.show();
        let _ = win.set_focus();
        let _ = win.set_size(LogicalSize::new(1280.0, 820.0));
    }
}

fn open_in_browser(url: &str) {
    #[cfg(target_os = "windows")]
    {
        let _ = Command::new("explorer.exe").arg(url).spawn();
    }
    #[cfg(not(target_os = "windows"))]
    {
        let _ = Command::new("xdg-open").arg(url).spawn();
    }
}

fn shutdown_service(app: &AppHandle) {
    if let Ok(mut guard) = app.state::<AppState>().service.lock() {
        if let Some(handle) = guard.take() {
            handle.shutdown();
        }
    }
}

fn try_wake_existing_instance() -> bool {
    let Ok(profile) = service::profile_directory() else {
        return false;
    };
    let Ok(contents) = fs::read_to_string(profile.join(INSTANCE_PORT_FILE)) else {
        return false;
    };
    let Ok(port) = contents.trim().parse::<u16>() else {
        return false;
    };
    if port == 0 {
        return false;
    }
    let address = SocketAddr::from((Ipv4Addr::LOCALHOST, port));
    let Ok(mut stream) = TcpStream::connect_timeout(&address, INSTANCE_WAKE_TIMEOUT) else {
        return false;
    };
    if stream.set_read_timeout(Some(INSTANCE_WAKE_TIMEOUT)).is_err()
        || stream.set_write_timeout(Some(INSTANCE_WAKE_TIMEOUT)).is_err()
        || stream.write_all(b"SHOW\n").is_err()
        || stream.flush().is_err()
    {
        return false;
    }
    let _ = stream.shutdown(Shutdown::Write);
    let mut response = String::new();
    let mut reader = BufReader::new(stream);
    reader.read_line(&mut response).is_ok() && response.trim().starts_with("OK")
}

fn bind_instance_wake_listener() -> Option<TcpListener> {
    let listener = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).ok()?;
    let port = listener.local_addr().ok()?.port();
    if let Ok(profile) = service::profile_directory() {
        let _ = fs::create_dir_all(&profile);
        let _ = fs::write(profile.join(INSTANCE_PORT_FILE), port.to_string());
    }
    Some(listener)
}

fn spawn_instance_wake_server(
    listener: TcpListener,
    target: Arc<Mutex<Option<AppHandle>>>,
    pending: Arc<AtomicBool>,
) {
    std::thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let mut reader = BufReader::new(&stream);
            let mut line = String::new();
            if reader.read_line(&mut line).is_ok() && line.trim() == "SHOW" {
                let mut writer = stream;
                let _ = writer.write_all(b"OK\n");
                let _ = writer.flush();
                if let Ok(guard) = target.lock() {
                    if let Some(app) = guard.as_ref() {
                        let ah = app.clone();
                        let _ = app.run_on_main_thread(move || show_main_window(&ah, None));
                        continue;
                    }
                }
                pending.store(true, Ordering::SeqCst);
            }
        }
    });
}

fn cleanup_instance_port_file() {
    if let Ok(profile) = service::profile_directory() {
        let _ = fs::remove_file(profile.join(INSTANCE_PORT_FILE));
    }
}

#[cfg(target_os = "windows")]
fn acquire_singleton_mutex() -> bool {
    #[link(name = "kernel32")]
    extern "system" {
        fn CreateMutexW(
            attributes: *const std::ffi::c_void,
            initial_owner: i32,
            name: *const u16,
        ) -> isize;
        fn GetLastError() -> u32;
    }
    let wide: Vec<u16> = SINGLETON_MUTEX_NAME
        .encode_utf16()
        .chain(std::iter::once(0))
        .collect();
    unsafe {
        let handle = CreateMutexW(std::ptr::null(), 0, wide.as_ptr());
        handle != 0 && GetLastError() != ERROR_ALREADY_EXISTS
    }
}
