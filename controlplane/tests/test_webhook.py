import hashlib
import hmac
import json

import pytest
from conftest import make_project

from app.projects import deploy


@pytest.fixture
def queued(monkeypatch):
    calls = []
    monkeypatch.setattr(deploy, "start_deployment", lambda pid, trigger: calls.append((pid, trigger)) or 42)
    return calls


def test_rejects_bad_or_missing_secret(client, queued):
    make_project("sales")
    assert client.post("/hooks/deploy/sales").status_code == 403
    assert client.post("/hooks/deploy/sales", headers={"X-Platform-Token": "wrong"}).status_code == 403
    assert client.post("/hooks/deploy/nope", headers={"X-Platform-Token": "hooksecret"}).status_code == 403
    assert queued == []


def test_platform_token(client, queued):
    pid = make_project("sales")
    r = client.post("/hooks/deploy/sales", headers={"X-Platform-Token": "hooksecret"})
    assert r.json() == {"status": "queued", "deployment": 42}
    assert queued == [(pid, "webhook")]


def test_github_signature_and_branch_filter(client, queued):
    make_project("sales")
    for ref, expected in (("refs/heads/main", "queued"), ("refs/heads/feature", "ignored")):
        body = json.dumps({"ref": ref}).encode()
        sig = "sha256=" + hmac.new(b"hooksecret", body, hashlib.sha256).hexdigest()
        r = client.post("/hooks/deploy/sales", content=body, headers={"X-Hub-Signature-256": sig})
        assert r.json()["status"] == expected
    assert len(queued) == 1


def test_gitea_and_gitlab(client, queued):
    make_project("sales")
    body = b'{"ref": "refs/heads/main"}'
    sig = hmac.new(b"hooksecret", body, hashlib.sha256).hexdigest()
    assert client.post("/hooks/deploy/sales", content=body, headers={"X-Gitea-Signature": sig}).status_code == 200
    assert client.post("/hooks/deploy/sales", content=body, headers={"X-Gitlab-Token": "hooksecret"}).status_code == 200
    bad = client.post("/hooks/deploy/sales", content=body + b" ", headers={"X-Gitea-Signature": sig})
    assert bad.status_code == 403
    assert len(queued) == 2
