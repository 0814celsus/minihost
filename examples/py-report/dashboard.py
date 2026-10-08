import marimo

app = marimo.App(width="medium")


@app.cell
def _():
    import json
    from datetime import datetime, timezone
    from pathlib import Path

    import marimo as mo

    path = Path("/data/measurements.json")
    rows = json.loads(path.read_text()) if path.exists() else []
    return datetime, mo, rows, timezone


@app.cell
def _(datetime, mo, rows, timezone):
    mo.md(f"""
    # Measurements dashboard

    **{len(rows)}** measurements · rendered {datetime.now(timezone.utc):%Y-%m-%d %H:%M} UTC
    """)
    return


@app.cell
def _(mo, rows):
    mo.ui.table(rows[-10:]) if rows else mo.md("No measurements yet: run the **collect** job.")
    return


if __name__ == "__main__":
    app.run()
