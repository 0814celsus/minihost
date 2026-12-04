import pytest

from app.projects.manifest import ManifestError, load, validate

FULL = {
    "runtime": "r",
    "app": {"entrypoint": "app/app.R", "idle_timeout": "10m", "memory": "1g"},
    "docs": [{"path": "reports/"}],
    "jobs": [{"name": "nightly-etl", "command": ["Rscript", "etl.R"], "schedule": "0 2 * * *",
              "timeout": "2h", "render_docs_after": True}],
    "env": {"MODE": "prod", "DEBUG": False, "N": 3},
}


def test_full_manifest_is_normalized():
    m = validate(FULL)
    assert m["app"] == {"entrypoint": "app/app.R", "command": None, "port": 3838,
                        "idle_timeout": 600, "memory": "1g", "forward_access_token": False}
    assert m["docs"] == [{"path": "reports", "render_on_deploy": True}]
    job = m["jobs"][0]
    assert job["timeout"] == 7200 and job["memory"] == "4g" and job["render_docs_after"] is True
    assert m["env"] == {"MODE": "prod", "DEBUG": "false", "N": "3"}


def test_string_command_runs_in_shell():
    m = validate({"runtime": "python", "jobs": [{"name": "a", "command": "python etl.py && echo ok"}]})
    assert m["jobs"][0]["command"] == ["sh", "-c", "python etl.py && echo ok"]
    assert m["jobs"][0]["schedule"] is None


def test_single_docs_table_is_accepted():
    m = validate({"runtime": "python", "docs": {"path": "report.qmd"}})
    assert m["docs"] == [{"path": "report.qmd", "render_on_deploy": True}]


@pytest.mark.parametrize("raw,message", [
    ({"runtime": "julia", "jobs": []}, "runtime"),
    ({"runtime": "r"}, "declares nothing"),
    ({"runtime": "r", "apps": {}}, "unknown key"),
    ({"runtime": "r", "app": {"port": 80}}, "entrypoint"),
    ({"runtime": "r", "app": {"entrypoint": "app.R", "forward_access_token": "yes"}},
     "forward_access_token"),
    ({"runtime": "r", "docs": [{"path": "../etc"}]}, "without '..'"),
    ({"runtime": "r", "docs": [{"path": "/abs"}]}, "relative"),
    ({"runtime": "r", "jobs": [{"name": "Bad Name", "command": "x"}]}, "lowercase"),
    ({"runtime": "r", "jobs": [{"name": "a", "command": "x"}, {"name": "a", "command": "y"}]}, "duplicate"),
    ({"runtime": "r", "jobs": [{"name": "a", "command": "x", "schedule": "every day"}]}, "cron"),
    ({"runtime": "r", "jobs": [{"name": "a", "command": "x", "timeout": "soon"}]}, "timeout"),
    ({"runtime": "r", "jobs": [{"name": "a"}]}, "command is required"),
    ({"runtime": "r", "jobs": [{"name": "a", "command": "x"}], "env": {"1BAD": "x"}}, "invalid variable"),
])
def test_invalid_manifests(raw, message):
    with pytest.raises(ManifestError, match=message):
        validate(raw)


def test_report_types_and_runtime_rules():
    m = validate({"runtime": "r", "docs": [{"path": "a.qmd"}, {"path": "b.Rmd"}, {"path": "c.ipynb"}, {"path": "site"}]})
    assert [d["path"] for d in m["docs"]] == ["a.qmd", "b.Rmd", "c.ipynb", "site"]
    with pytest.raises(ManifestError, match="needs runtime"):
        validate({"runtime": "python", "docs": [{"path": "b.Rmd"}]})
    with pytest.raises(ManifestError, match="need runtime"):
        validate({"runtime": "r", "docs": [{"path": "nb.py"}]})
    with pytest.raises(ManifestError, match="use a .qmd"):
        validate({"runtime": "r", "docs": [{"path": "data.csv"}]})
    with pytest.raises(ManifestError, match="same folder"):
        validate({"runtime": "r", "docs": [{"path": "a.qmd"}, {"path": "a.Rmd"}]})


def test_load_checks_marimo_notebooks(tmp_path):
    (tmp_path / "platform.toml").write_text('runtime = "python"\n[[docs]]\npath = "nb.py"\n')
    (tmp_path / "nb.py").write_text("print('plain script')\n")
    with pytest.raises(ManifestError, match="not a marimo notebook"):
        load(tmp_path)
    (tmp_path / "nb.py").write_text("import marimo\napp = marimo.App()\n")
    assert load(tmp_path)["docs"][0]["path"] == "nb.py"


def test_load_checks_files_exist(tmp_path):
    (tmp_path / "platform.toml").write_text('runtime = "python"\n[app]\nentrypoint = "app.py"\n')
    with pytest.raises(ManifestError, match="does not exist"):
        load(tmp_path)
    (tmp_path / "app.py").write_text("")
    assert load(tmp_path)["app"]["entrypoint"] == "app.py"


def test_load_reports_missing_and_invalid_toml(tmp_path):
    with pytest.raises(ManifestError, match="not found"):
        load(tmp_path)
    (tmp_path / "platform.toml").write_text("runtime = ")
    with pytest.raises(ManifestError, match="not valid TOML"):
        load(tmp_path)
