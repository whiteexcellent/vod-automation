"""OS-held locks survive neither crash nor exit, unlike stale PID files."""

import os
import stat
from pathlib import Path


class WorkerLock:
    def __init__(self, root, name="worker.lock"):
        self.path = Path(os.path.abspath(Path(root) / name))
        self.file = None

    def __enter__(self):
        if self.file is not None:
            raise RuntimeError("Bu işleyici kilidi zaten kullanımda")
        def directory_chain(create=False):
            current, identities = Path(self.path.anchor), []
            for part in (None, *self.path.parent.parts[1:]):
                if part is not None:
                    current /= part
                try:
                    info = current.lstat()
                except FileNotFoundError:
                    if not create:
                        raise
                    try:
                        current.mkdir()
                    except FileExistsError:
                        pass
                    info = current.lstat()
                if not stat.S_ISDIR(info.st_mode) or getattr(info, "st_file_attributes", 0) & 0x400:
                    raise RuntimeError("İşleyici kilidinin klasörleri dosya bağlantısı olamaz")
                identities.append((info.st_dev, info.st_ino))
            return tuple(identities)

        parents = directory_chain(create=True)
        try:
            previous = self.path.lstat()
        except FileNotFoundError:
            previous = None

        def regular(value):
            return (stat.S_ISREG(value.st_mode) and value.st_nlink == 1
                    and not getattr(value, "st_file_attributes", 0) & 0x400)

        def identity(value):
            return value.st_dev, value.st_ino

        if previous is not None and not regular(previous):
            raise RuntimeError("İşleyici kilit dosyası bir bağlantı olamaz")
        fd = None
        try:
            fd = os.open(self.path, os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0)
                         | getattr(os, "O_BINARY", 0), 0o600)
            opened, current = os.fstat(fd), self.path.lstat()
            if (not regular(opened) or not regular(current) or identity(opened) != identity(current)
                    or previous is not None and identity(previous) != identity(opened)
                    or parents != directory_chain()):
                raise RuntimeError("İşleyici kilidinin konumu değişti; işlem başlatılmadı")
            self.file = os.fdopen(fd, "r+b")
            fd = None
            if opened.st_size == 0:
                self.file.write(b"0")
                self.file.flush()
            self.file.seek(0)
            if os.name == "nt":
                import msvcrt
                msvcrt.locking(self.file.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(self.file, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except (OSError, RuntimeError) as exc:
            if fd is not None:
                os.close(fd)
            if self.file is not None:
                self.file.close()
            self.file = None
            if isinstance(exc, RuntimeError):
                raise
            raise RuntimeError("Bu veri klasörü için başka bir işlemci zaten çalışıyor") from None
        return self

    def __exit__(self, *args):
        if self.file:
            try:
                if os.name == "nt":
                    import msvcrt
                    self.file.seek(0)
                    msvcrt.locking(self.file.fileno(), msvcrt.LK_UNLCK, 1)
                else:
                    import fcntl
                    fcntl.flock(self.file, fcntl.LOCK_UN)
            finally:
                self.file.close()
                self.file = None
