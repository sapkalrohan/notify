package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"regexp"
	"strings"
	"time"
)

type Mail struct{ st *Store }

func (m Mail) Ready() bool {
	return m.st.Get("smtp_host") != "" && m.st.Get("smtp_from") != "" && m.st.Secret("smtp_pass") != ""
}

var urlRE = regexp.MustCompile(`https://[^\s<>"]+`)

func wrap64(s string) string {
	b := base64.StdEncoding.EncodeToString([]byte(s))
	var o strings.Builder
	for len(b) > 76 {
		o.WriteString(b[:76] + "\r\n")
		b = b[76:]
	}
	return o.String() + b + "\r\n"
}

func buildMail(from mail.Address, to, subject, body, id string) []byte {
	page := urlRE.ReplaceAllStringFunc(html.EscapeString(body), func(u string) string { return `<a href="` + u + `">` + u + `</a>` })
	page = `<div style="font:16px/1.5 sans-serif">` + strings.ReplaceAll(page, "\n", "<br>") + `</div>`
	domain := from.Address[strings.LastIndexByte(from.Address, '@')+1:]
	b := "=_notify_" + id
	var o bytes.Buffer
	fmt.Fprintf(&o, "From: %s\r\nTo: <%s>\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\nMIME-Version: 1.0\r\nAuto-Submitted: auto-generated\r\nContent-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n",
		from.String(), to, mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z), id, domain, b)
	for _, p := range [][2]string{{"text/plain", body}, {"text/html", page}} {
		fmt.Fprintf(&o, "--%s\r\nContent-Type: %s; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n%s", b, p[0], wrap64(p[1]))
	}
	fmt.Fprintf(&o, "--%s--\r\n", b)
	return o.Bytes()
}

func (m Mail) Send(ctx context.Context, to, subject, body, id string) error {
	host, port := m.st.Get("smtp_host"), m.st.Or("smtp_port", "465")
	from, err := mail.ParseAddress(m.st.Get("smtp_from"))
	if err != nil {
		return permanent{errors.New("the sender address isn't valid")}
	}
	from.Name = m.st.Or("smtp_name", "Sapkalflix")
	if realEmail(to) == "" {
		return permanent{errors.New("that email address isn't valid")}
	}
	if subject == "" {
		subject = "Sapkalflix"
	}
	conf := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	d := &net.Dialer{Timeout: 20 * time.Second}
	var conn net.Conn
	if port == "465" {
		conn, err = (&tls.Dialer{NetDialer: d, Config: conf}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	} else {
		conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	}
	if err != nil {
		return fmt.Errorf("can't reach the mail server: %v", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("the mail server didn't answer properly: %v", err)
	}
	if port != "465" {
		if err := c.StartTLS(conf); err != nil {
			return fmt.Errorf("the mail server refused a secure connection: %v", err)
		}
	}
	if err := c.Auth(smtp.PlainAuth("", m.st.Get("smtp_user"), m.st.Secret("smtp_pass"), host)); err != nil {
		return errors.New("the mail server refused the login")
	}
	if err := c.Mail(from.Address); err != nil {
		return fmt.Errorf("the mail server refused the sender: %v", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("the mail server refused the address: %v", err)
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(buildMail(*from, to, subject, body, id)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("the mail server refused the message: %v", err)
	}
	_ = c.Quit()
	return nil
}
