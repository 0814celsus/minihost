"""Pretend to collect measurements and store them for the report."""

import json
import random
from datetime import datetime, timezone
from pathlib import Path

out = Path("/data/measurements.json")
history = json.loads(out.read_text()) if out.exists() else []
history.append({"at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                "value": round(random.gauss(50, 8), 2)})
out.write_text(json.dumps(history[-50:], indent=2))
print(f"stored {len(history[-50:])} measurements in {out}")
