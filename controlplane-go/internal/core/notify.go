package core

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"time"

	"minihost/internal/config"
)

// NotifyFailure e-mails the operator about a failed job or deployment, if mail is
// configured. It returns at once; a broken mail setup must not break jobs.
func (c *Core) NotifyFailure(subject, body string) {
	if c.Cfg.SMTPHost == "" || c.Cfg.NotifyEmail == "" {
		return
	}
	Go("notify", func() {
		if err := sendMail(c.Cfg, "[miniHost] "+subject, body); err != nil {
			slog.Error("sending a notification failed", "error", err)
		}
	})
}

func sendMail(cfg *config.Config, subject, body string) error {
	from, err := mail.ParseAddress(cfg.SMTPFrom)
	if err != nil {
		return fmt.Errorf("PLATFORM_SMTP_FROM: %w", err)
	}
	to, err := mail.ParseAddressList(cfg.NotifyEmail)
	if err != nil {
		return fmt.Errorf("PLATFORM_NOTIFY_EMAIL: %w", err)
	}
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n",
		cfg.SMTPFrom, cfg.NotifyEmail, mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z))
	qp := quotedprintable.NewWriter(&msg)
	if _, err := qp.Write([]byte(body)); err != nil {
		return err
	}
	if err := qp.Close(); err != nil {
		return err
	}

	conn, err := net.DialTimeout("tcp", net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort)), 30*time.Second)
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	client, err := smtp.NewClient(conn, cfg.SMTPHost)
	if err != nil {
		return errors.Join(err, conn.Close())
	}
	defer client.Close()
	if err := client.StartTLS(&tls.Config{ServerName: cfg.SMTPHost}); err != nil {
		return err
	}
	if cfg.SMTPUser != "" {
		if err := client.Auth(smtp.PlainAuth("", cfg.SMTPUser, cfg.SMTPPassword, cfg.SMTPHost)); err != nil {
			return err
		}
	}
	if err := client.Mail(from.Address); err != nil {
		return err
	}
	for _, a := range to {
		if err := client.Rcpt(a.Address); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg.Bytes()); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return client.Quit()
}
