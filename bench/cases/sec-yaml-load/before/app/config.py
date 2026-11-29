from pathlib import Path

import yaml

DEFAULTS = {"workers": 4, "queue": "default", "timeout_s": 300}


def load_config(path: Path) -> dict:
    with path.open(encoding="utf-8") as fh:
        data = yaml.safe_load(fh) or {}
    return {**DEFAULTS, **data}
