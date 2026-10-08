import json
import os

import pytest

from app.runtime import reports
from app.runtime.containers import RunResult

ONE = [{"path": "report.qmd", "render_on_deploy": True}]
MANY = [{"path": "reports/Sales Q1.qmd", "render_on_deploy": True},
        {"path": "notebooks/explore.ipynb", "render_on_deploy": False},
        {"path": "monthly.Rmd", "render_on_deploy": True},
        {"path": "dash.py", "render_on_deploy": True},
        {"path": "site", "render_on_deploy": True}]


def test_doc_types_and_slugs():
    assert [reports.doc_type(d["path"]) for d in MANY] == ["quarto", "jupyter", "rmarkdown", "marimo", "quarto"]
    assert reports.slug("reports/Sales Q1.qmd") == "reports-sales-q1"
    assert reports.entry_file("monthly.Rmd") == "monthly.html" and reports.entry_file("site") == "index.html"
    with pytest.raises(ValueError):
        reports.doc_type("data.csv")


def test_slots_and_urls():
    assert reports.slot(ONE[0], ONE) == "report"          # own folder even when alone
    assert reports.latest_url("p", ONE[0], ONE) == "/docs/p/report/report.html"
    assert reports.latest_url("p", MANY[2], MANY) == "/docs/p/monthly/monthly.html"


def test_render_commands_per_type():
    script = reports.render_script(MANY, MANY)
    assert "quarto render '/app/reports/Sales Q1.qmd' --output-dir /out/reports-sales-q1" in script
    assert "quarto render /app/notebooks/explore.ipynb --execute --output-dir /out/notebooks-explore" in script
    assert 'rmarkdown::render("/app/monthly.Rmd", output_dir = "/out/monthly"' in script
    assert "marimo export html dash.py -o /out/dash/dash.html --no-include-code" in script
    assert "quarto render /app/site --output-dir /out/site" in script
    assert "--output-dir /out/report" in reports.render_script(ONE, ONE)


@pytest.fixture
def fake_container(monkeypatch):
    """Simulate the render container: write each target's entry file into its slot."""
    calls = []

    def start_container(**kw):
        out = kw["extra_volumes"]
        release = next(iter(out))
        calls.append(kw["command"][2])
        return release

    def follow(release, log_path, deadline, since=None):
        script = calls[-1]
        for line in script.splitlines():
            if "--output-dir" in line or " -o " in line or "output_dir" in line:
                for d in MANY + ONE:
                    s = reports.slug(d["path"])
                    if f"/out/{s}" in line:
                        target = os.path.join(release, s)
                        os.makedirs(target, exist_ok=True)
                        with open(os.path.join(target, reports.entry_file(d["path"])), "w") as f:
                            f.write(f"rendered {len(calls)}")
        return RunResult(exit_code=0, timed_out=False)

    monkeypatch.setattr(reports, "start_container", start_container)
    monkeypatch.setattr(reports, "follow", follow)
    monkeypatch.setattr(reports.os, "chown", lambda *a: None)
    return calls


def test_render_single_report_keeps_the_others(settings_env, fake_container, tmp_path):
    log = tmp_path / "log"
    first = reports.render(project="p", image="img", docs=MANY, targets=MANY, release_id="r1",
                           env={}, log_path=log, trigger="deploy", commit="abc")
    reports.publish("p", first)
    second = reports.render(project="p", image="img", docs=MANY, targets=[MANY[2]], release_id="r2",
                            env={}, log_path=log, trigger="schedule", run_id=7)
    assert "monthly.Rmd" in fake_container[-1] and "Sales" not in fake_container[-1]
    assert (second / "monthly" / "monthly.html").read_text() == "rendered 2"
    assert (second / "reports-sales-q1" / "Sales Q1.html").read_text() == "rendered 1"   # carried over
    index = (second / "index.html").read_text()
    assert reports.INDEX_MARKER in index and 'href="monthly/monthly.html"' in index


def test_history_keeps_versions_newest_first(settings_env, fake_container, tmp_path, monkeypatch):
    monkeypatch.setattr(settings_env, "keep_report_versions", 2)
    for i in range(3):
        rel = reports.render(project="p", image="img", docs=ONE, targets=ONE, release_id=f"r{i}",
                             env={}, log_path=tmp_path / "log", trigger="schedule", run_id=i + 1)
        reports.publish("p", rel)
    v = reports.versions("p", ONE[0])
    assert len(v) == 2 and [x["run_id"] for x in v] == [3, 2]
    assert v[0]["url"].startswith("/docs/p/_history/report/") and v[0]["url"].endswith("-r3/report.html")
    meta = json.loads((settings_env.sites_dir / "p" / "history" / "report" / v[0]["url"].split("/")[-2] / "_meta.json").read_text())
    assert meta["trigger"] == "schedule"


def test_failed_render_leaves_no_release(settings_env, monkeypatch, tmp_path):
    monkeypatch.setattr(reports, "start_container", lambda **kw: None)
    monkeypatch.setattr(reports, "follow", lambda *a, **k: RunResult(exit_code=1, timed_out=False))
    monkeypatch.setattr(reports.os, "chown", lambda *a: None)
    with pytest.raises(reports.RenderError, match="exit code 1"):
        reports.render(project="p", image="img", docs=ONE, targets=ONE, release_id="bad", env={},
                       log_path=tmp_path / "log", trigger="manual")
    assert not reports.release_exists("p", "bad")


def test_index_redirects_single_and_keeps_own(tmp_path):
    reports._write_index(tmp_path, "p", ONE)
    assert "url=report/report.html" in (tmp_path / "index.html").read_text()
    (tmp_path / "index.html").write_text("my website")
    reports._write_index(tmp_path, "p", ONE)
    assert (tmp_path / "index.html").read_text() == "my website"


def test_publish_swaps_symlink_and_prunes(settings_env):
    releases = settings_env.sites_dir / "p" / "releases"
    for i in range(4):
        (releases / f"r{i}").mkdir(parents=True)
        os.utime(releases / f"r{i}", (i, i))
    reports.publish("p", releases / "r0")
    assert os.readlink(settings_env.sites_dir / "p" / "current") == "releases/r0"
    reports.publish("p", releases / "r3")
    reports.publish("p", releases / "r0")
    reports.prune_releases("p", keep=2)
    assert sorted(x.name for x in releases.iterdir()) == ["r0", "r2", "r3"]
