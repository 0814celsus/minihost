import json

import pytest
from conftest import login, make_project, make_user

SPEC_FORM = {"frequency": "weekly", "start": "2026-10-12", "hour": "5", "minute": "45",
             "timezone": "Europe/Vienna", "weekdays": ["1", "3"]}


def make_command_job(project_id, cron="0 2 * * *"):
    from app.db import session_scope
    from app.models import Deployment, Job, Project
    with session_scope() as s:
        p = s.get(Project, project_id)
        d = Deployment(project=p, status="success", commit_sha="abc123", image_tag="img",
                       manifest_json=json.dumps({"runtime": "python", "app": None, "docs": [], "env": {},
                                                 "jobs": [{"name": "etl", "command": ["python", "etl.py"],
                                                           "schedule": cron, "timeout": 600, "memory": "1g",
                                                           "render_docs_after": False}]}))
        s.add(d)
        s.flush()
        p.current_deployment_id = d.id
        j = Job(project=p, name="etl", kind="command", command_json='["python", "etl.py"]',
                schedule=cron, timeout_seconds=600, memory="1g")
        s.add(j)
        s.flush()
        return j.id


@pytest.fixture
def scheduler(monkeypatch):
    from apscheduler.schedulers.background import BackgroundScheduler

    from app.runtime import jobs
    sched = BackgroundScheduler(timezone="Europe/Vienna")
    sched.start(paused=True)
    monkeypatch.setattr(jobs, "scheduler", sched)
    jobs._scheduled.clear()
    yield sched
    sched.shutdown(wait=False)
    jobs._scheduled.clear()


def trigger_fields(sched, job_id):
    t = sched.get_job(f"job-{job_id}").trigger
    return {f.name: str(f) for f in t.fields}


def test_ui_schedule_overrides_cron_and_falls_back(client, scheduler):
    from app.db import session_scope
    from app.models import Job
    from app.runtime import jobs
    from app.schedules import parse
    jid = make_command_job(make_project("sales"))
    jobs.sync_schedules()
    assert trigger_fields(scheduler, jid)["hour"] == "2"                       # cron from platform.toml
    with session_scope() as s:
        s.get(Job, jid).schedule_spec = parse(SPEC_FORM).to_json()
    jobs.sync_schedules()
    fields = trigger_fields(scheduler, jid)
    assert fields["hour"] == "5" and fields["minute"] == "45" and fields["day_of_week"] == "tue,thu"
    with session_scope() as s:
        s.get(Job, jid).schedule_spec = None
    jobs.sync_schedules()
    assert trigger_fields(scheduler, jid)["hour"] == "2"                       # back to the cron line


def test_manual_only_job_can_get_a_schedule(client, scheduler):
    from app.db import session_scope
    from app.models import Job
    from app.runtime import jobs
    from app.schedules import parse
    jid = make_command_job(make_project("sales"), cron=None)
    jobs.sync_schedules()
    assert scheduler.get_job(f"job-{jid}") is None
    with session_scope() as s:
        s.get(Job, jid).schedule_spec = parse(SPEC_FORM).to_json()
    jobs.sync_schedules()
    assert scheduler.get_job(f"job-{jid}") is not None


def test_job_schedule_pages(client):
    from app.db import session_scope
    from app.models import Job
    make_user("admin", admin=True)
    jid = make_command_job(make_project("sales"))
    csrf = login(client, "admin")
    page = client.get(f"/schedules/{jid}")
    assert "Schedule a job" in page.text and "<code>0 2 * * *</code>" in page.text
    r = client.post(f"/schedules/{jid}", data={**SPEC_FORM, "csrf": csrf}, follow_redirects=False)
    assert r.headers["location"] == "/projects/sales#jobs"
    project = client.get("/projects/sales").text
    assert "Every Tuesday and Thursday at 05:45" in project and "replaces <code>0 2 * * *</code>" in project
    assert "Use the platform.toml schedule" in client.get(f"/schedules/{jid}").text
    client.post(f"/schedules/{jid}/delete", data={"csrf": csrf})
    with session_scope() as s:
        j = s.get(Job, jid)
        assert j is not None and j.schedule_spec is None and j.schedule == "0 2 * * *"


def test_job_schedule_api(client):
    from test_api import auth, token_for
    h = auth(token_for("admin"))
    jid = make_command_job(make_project("sales"))
    r = client.put(f"/api/v1/jobs/{jid}/schedule", headers=h,
                   json={"frequency": "monthly", "month_day": "last", "start": "2026-10-01", "hour": 23})
    assert r.status_code == 200 and r.json()["schedule"].startswith("Monthly on the last day at 23:00")
    job = client.get("/api/v1/projects/sales", headers=h).json()["jobs"][0]
    assert job["schedule_source"] == "ui" and job["schedule"] == "0 2 * * *"
    r = client.delete(f"/api/v1/jobs/{jid}/schedule", headers=h)
    assert r.json()["now"] == "platform.toml cron 0 2 * * *"
    assert client.get("/api/v1/projects/sales", headers=h).json()["jobs"][0]["schedule_source"] == "platform.toml"
