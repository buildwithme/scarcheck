from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone

SESSION_TTL = timedelta(days=14)


@dataclass
class Session:
    user_id: int
    token_hash: str
    created_at: datetime = field(default_factory=lambda: datetime.now(timezone.utc))

    @property
    def expires_at(self) -> datetime:
        return self.created_at + SESSION_TTL

    def expired(self, now: datetime | None = None) -> bool:
        return (now or datetime.now(timezone.utc)) >= self.expires_at
