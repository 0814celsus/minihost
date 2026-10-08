"""Optional e-mail notifications for failed jobs and deployments."""

import logging
import smtplib
import threading
from email.message import EmailMessage

from app.config import get_settings

log = logging.getLogger(__name__)


def notify_failure(subject: str, body: str) -> None:
    s = get_settings()
    if not (s.smtp_host and s.notify_email):
        return
    threading.Thread(target=_send, args=(subject, body), daemon=True).start()


def _send(subject: str, body: str) -> None:
    s = get_settings()
    msg = EmailMessage()
    msg["From"], msg["To"], msg["Subject"] = s.smtp_from, s.notify_email, f"[platform] {subject}"
    msg.set_content(body)
    try:
        with smtplib.SMTP(s.smtp_host, s.smtp_port, timeout=30) as smtp:
            smtp.starttls()
            if s.smtp_user:
                smtp.login(s.smtp_user, s.smtp_password or "")
            smtp.send_message(msg)
    except Exception:  # noqa: BLE001 - a broken mail setup must not break jobs
        log.exception("sending notification failed")
