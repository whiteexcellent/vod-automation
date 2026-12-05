class Blocked(Exception):
    """An operator must correct the configuration or reconcile remote state."""


class Paused(Blocked):
    """A cooperative pause; it must not spend an attempt or discard work."""

    def __init__(self, message, retry_after=None):
        super().__init__(message)
        self.retry_after = retry_after


class WaitingForSpace(Blocked):
    """A local capacity wait; it must not consume network retry attempts."""

    def __init__(self, required_bytes, free_bytes, *, reserve_bytes=0, retry_after=300):
        self.required_bytes = max(0, int(required_bytes))
        self.free_bytes = max(0, int(free_bytes))
        self.reserve_bytes = max(0, int(reserve_bytes))
        self.retry_after = max(30, int(retry_after))
        super().__init__(
            f"Disk alanı bekleniyor: {self.required_bytes / 1e9:.2f} GB gerekli, "
            f"{self.free_bytes / 1e9:.2f} GB kullanılabilir. Alan açıldığında yeniden kontrol edilecek."
        )


class Retry(Exception):
    """A transient failure with an optional minimum delay, in seconds."""

    def __init__(self, message, retry_after=None):
        super().__init__(message)
        self.retry_after = retry_after


class SourceNotReady(Retry):
    """A confirmed live/finalizing source; wait without spending retry budget."""

    def __init__(self, message="Kick VOD arşivi henüz hazır değil; yeniden kontrol edilecek", retry_after=300):
        super().__init__(message, retry_after=retry_after)
