class Blocked(Exception):
    """An operator must correct the configuration or reconcile remote state."""


class Retry(Exception):
    """A transient failure with an optional minimum delay, in seconds."""

    def __init__(self, message, retry_after=None):
        super().__init__(message)
        self.retry_after = retry_after
