use std::env;
use std::io::{self, Read, Write};
use std::net::{Ipv4Addr, SocketAddr, TcpStream};
#[cfg(target_os = "windows")]
use std::os::windows::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::thread;
use std::time::{Duration, Instant};

#[cfg(target_os = "windows")]
const CREATE_NO_WINDOW: u32 = 0x0800_0000;

pub const DEFAULT_PORT: u16 = 8787;
const PROBE_TIMEOUT: Duration = Duration::from_millis(250);
const STARTUP_TIMEOUT: Duration = Duration::from_secs(15);
const STARTUP_POLL: Duration = Duration::from_millis(150);

pub struct ServiceHandle {
    child: Option<Child>,
}

impl ServiceHandle {
    pub fn shutdown(mut self) {
        let Some(mut child) = self.child.take() else {
            return;
        };
        if !matches!(child.try_wait(), Ok(Some(_))) {
            let _ = child.kill();
            let _ = child.wait();
        }
    }
}

#[cfg(target_os = "windows")]
pub fn profile_directory() -> io::Result<PathBuf> {
    env::var_os("LOCALAPPDATA")
        .filter(|path| !path.is_empty())
        .map(|path| PathBuf::from(path).join("VODAutomationStudio"))
        .ok_or_else(|| io::Error::other("LOCALAPPDATA kullanılamıyor."))
}

#[cfg(not(target_os = "windows"))]
pub fn profile_directory() -> io::Result<PathBuf> {
    env::var_os("HOME")
        .filter(|path| !path.is_empty())
        .map(|path| PathBuf::from(path).join(".local").join("share").join("vod-automation-studio"))
        .ok_or_else(|| io::Error::other("HOME kullanılamıyor."))
}

pub fn find_project_root() -> io::Result<PathBuf> {
    let mut candidates = Vec::new();
    if let Ok(exe) = env::current_exe() {
        if let Ok(canon) = dunce::canonicalize(&exe) {
            if let Some(dir) = canon.parent() {
                candidates.push(dir.to_path_buf());
            }
        }
    }
    if let Ok(cwd) = env::current_dir() {
        if let Ok(canon) = dunce::canonicalize(&cwd) {
            candidates.push(canon);
        }
    }
    for start in candidates {
        let mut cur: Option<&Path> = Some(start.as_path());
        while let Some(dir) = cur {
            if dir.join("vod").join("app.py").is_file() && dir.join("config.json").is_file() {
                return Ok(dir.to_path_buf());
            }
            cur = dir.parent();
        }
    }
    Err(io::Error::other(
        "Proje kökü (vod/app.py ve config.json) bulunamadı.",
    ))
}

pub fn is_healthy(port: u16) -> bool {
    let address = SocketAddr::from((Ipv4Addr::LOCALHOST, port));
    let Ok(mut stream) = TcpStream::connect_timeout(&address, PROBE_TIMEOUT) else {
        return false;
    };
    let request = format!(
        "GET /health HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nConnection: close\r\n\r\n"
    );
    if stream.set_read_timeout(Some(PROBE_TIMEOUT)).is_err()
        || stream.set_write_timeout(Some(PROBE_TIMEOUT)).is_err()
        || stream.write_all(request.as_bytes()).is_err()
    {
        return false;
    }
    let mut response = String::new();
    if stream.take(2048).read_to_string(&mut response).is_err() {
        return false;
    }
    response.starts_with("HTTP/1.1 200 ") || response.starts_with("HTTP/1.0 200 ")
}

pub fn ensure_running(port: u16) -> io::Result<ServiceHandle> {
    if is_healthy(port) {
        return Ok(ServiceHandle { child: None });
    }
    let root = find_project_root()?;
    let python = if cfg!(target_os = "windows") {
        root.join(".venv").join("Scripts").join("python.exe")
    } else {
        root.join(".venv").join("bin").join("python")
    };
    if !python.is_file() {
        return Err(io::Error::other(format!(
            "Python sanal ortamı bulunamadı: {}",
            python.display()
        )));
    }
    let mut cmd = Command::new(&python);
    cmd.arg("-u")
        .arg("-m")
        .arg("vod.app")
        .arg("--config")
        .arg(root.join("config.json"))
        .arg("serve")
        .current_dir(&root)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    #[cfg(target_os = "windows")]
    cmd.creation_flags(CREATE_NO_WINDOW);

    let mut child = cmd.spawn()?;
    let deadline = Instant::now() + STARTUP_TIMEOUT;
    while Instant::now() < deadline {
        if is_healthy(port) {
            return Ok(ServiceHandle { child: Some(child) });
        }
        if let Ok(Some(status)) = child.try_wait() {
            return Err(io::Error::other(format!(
                "Yerel VOD sunucusu beklenmedik şekilde kapandı ({status})."
            )));
        }
        thread::sleep(STARTUP_POLL);
    }
    let _ = child.kill();
    let _ = child.wait();
    Err(io::Error::other(
        "Yerel VOD sunucusu /health kontrolüne zamanında yanıt vermedi.",
    ))
}
