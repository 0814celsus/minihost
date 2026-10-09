from app.runtime.apps import (ACTIVITY_THRESHOLD_BYTES, app_command, is_idle, net_activity,
                              traefik_labels)


def test_is_idle():
    base = dict(now=10_000, idle_timeout=600, started_at=1_000)
    assert is_idle(**base, net_changed_at=None, last_request=None)
    assert not is_idle(**base, net_changed_at=9_500, last_request=None)   # websocket traffic
    assert not is_idle(**base, net_changed_at=1_000, last_request=9_900)  # recent page load
    assert not is_idle(now=10_000, idle_timeout=600, started_at=9_800, net_changed_at=None, last_request=None)


def test_r_shiny_command_quotes_path():
    m = {"runtime": "r", "app": {"command": None, "entrypoint": "app/it's.R", "port": 3838}}
    cmd = app_command(m)
    assert cmd[:3] == ["R", "-q", "-e"]
    assert "shiny::runApp('app/it\\'s.R', host = '0.0.0.0', port = 3838" in cmd[3]


def test_python_shiny_and_custom_command():
    assert app_command({"runtime": "python", "app": {"command": None, "entrypoint": "app.py", "port": 8000}}) == \
        ["shiny", "run", "--host", "0.0.0.0", "--port", "8000", "app.py"]
    custom = ["streamlit", "run", "x.py"]
    assert app_command({"runtime": "python", "app": {"command": custom, "entrypoint": None, "port": 1}}) == custom


def test_traefik_labels_route_and_strip_prefix():
    labels = traefik_labels("sales", 3838)
    assert labels["traefik.http.routers.app-sales.rule"] == "PathPrefix(`/apps/sales/`)"
    assert labels["traefik.http.middlewares.app-sales-strip.stripprefix.prefixes"] == "/apps/sales"
    assert "platform-auth@file" in labels["traefik.http.routers.app-sales.middlewares"]
    assert labels["traefik.http.services.app-sales.loadbalancer.server.port"] == "3838"
    assert labels["traefik.http.routers.app-sales.entrypoints"] == "websecure"
    assert labels["traefik.http.routers.app-sales.tls"] == "true"


def test_net_activity_ignores_background_noise():
    first = net_activity(None, 1000, now=100)
    assert first == (1000, 100)
    noise = net_activity(first, 1000 + 300, now=160)           # ARP / pings
    assert noise == (1300, 100)
    used = net_activity(noise, 1300 + ACTIVITY_THRESHOLD_BYTES, now=220)
    assert used == (1300 + ACTIVITY_THRESHOLD_BYTES, 220)
