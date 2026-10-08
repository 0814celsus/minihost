import json

from conftest import login, make_project, make_user


def make_report_job(project_id, path="report.qmd", deployed=True):
    from app.db import session_scope
    from app.models import Deployment, Job, Project
    with session_scope() as s:
        p = s.get(Project, project_id)
        if deployed:
            d = Deployment(project=p, status="success", commit_sha="abc123", image_tag="img",
                           manifest_json=json.dumps({"runtime": "r", "app": None, "jobs": [], "env": {},
                                                     "docs": [{"path": path, "render_on_deploy": True}]}))
            s.add(d)
            s.flush()
            p.current_deployment_id = d.id
        j = Job(project=p, kind="report", name="report:x", doc_path=path, command_json="[]",
                timeout_seconds=600, memory="1g")
        s.add(j)
        s.flush()
        return j.id


FORM = {"frequency": "weekly", "start": "2026-10-12", "hour": "7", "minute": "15",
        "timezone": "Europe/Vienna", "weekdays": ["0", "4"]}


def test_schedule_page_preview_save_and_remove(client):
    from app.db import session_scope
    from app.models import Job
    make_user("admin", admin=True)
    jid = make_report_job(make_project("sales"))
    csrf = login(client, "admin")

    page = client.get(f"/schedules/{jid}")
    assert page.status_code == 200 and 'type="date"' in page.text and "Every day at 06:00" in page.text

    preview = client.post(f"/schedules/{jid}/preview", data={**FORM, "csrf": csrf})
    assert "Every Monday and Friday at 07:15 (Europe/Vienna)" in preview.text
    assert preview.text.count("<li>") == 5

    bad = client.post(f"/schedules/{jid}/preview", data={**FORM, "weekdays": [], "csrf": csrf})
    assert "Pick at least one weekday" in bad.text

    r = client.post(f"/schedules/{jid}", data={**FORM, "csrf": csrf}, follow_redirects=False)
    assert r.status_code == 303 and r.headers["location"] == "/projects/sales#reports"
    with session_scope() as s:
        spec = s.get(Job, jid).spec
        assert spec.weekdays == [0, 4] and spec.hour == 7 and spec.timezone == "Europe/Vienna"

    project_page = client.get("/projects/sales").text
    assert "Every Monday and Friday at 07:15" in project_page and "Edit schedule" in project_page

    client.post(f"/schedules/{jid}/delete", data={"csrf": csrf})
    with session_scope() as s:
        assert s.get(Job, jid).schedule_spec is None


def test_invalid_schedule_is_rejected(client):
    make_user("admin", admin=True)
    jid = make_report_job(make_project("sales"))
    csrf = login(client, "admin")
    r = client.post(f"/schedules/{jid}", data={**FORM, "frequency": "monthly", "month_day": "", "csrf": csrf})
    assert r.status_code == 400 and "day of the month" in r.text


def test_viewers_see_reports_page_but_not_schedule_editor(client):
    uid = make_user("viewer")
    make_user("admin", admin=True)
    jid = make_report_job(make_project("sales", grant_to=[uid]))
    login(client, "viewer")
    page = client.get("/reports/sales")
    assert page.status_code == 200 and "report.qmd" in page.text and "Not rendered yet" in page.text
    assert client.get(f"/schedules/{jid}").status_code == 403


def test_reports_page_hidden_from_unauthorized_viewers(client):
    make_user("viewer")
    make_report_job(make_project("sales"))
    login(client, "viewer")
    assert client.get("/reports/sales").status_code == 404
