package main

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"log"
	"math/rand/v2"
	"mime"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const smtpTimeout = 30 * time.Second

// pendingEmails lets main wait for alerts still being sent at shutdown.
var pendingEmails sync.WaitGroup

// logMu serializes writes when several checks share one log file.
var logMu sync.Mutex

// notify records an event (DOWN, RECOVERED, WARNING) in the log file and by email.
func notify(cfg RequestInfo, event, msg string) {
	if cfg.Log {
		writeLog(cfg, event, msg)
	}
	if cfg.Email {
		pendingEmails.Add(1)
		go func() {
			defer pendingEmails.Done()
			if err := sendEmail(cfg, event, msg); err != nil {
				log.Printf("[%s] sending email: %v", cfg.Name, err)
			}
		}()
	}
}

func writeLog(cfg RequestInfo, event, msg string) {
	line := fmt.Sprintf("%s %s [%s] %s\n", time.Now().Format(time.RFC3339), event, cfg.Name,
		strings.ReplaceAll(msg, "\n", " | "))
	logMu.Lock()
	defer logMu.Unlock()
	f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err == nil {
		_, err = f.WriteString(line)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		log.Printf("[%s] writing log file %s: %v", cfg.Name, cfg.LogFile, err)
	}
}

func recipients(cfg RequestInfo) []string {
	var to []string
	for _, a := range strings.Split(cfg.EmailAddress, ",") {
		if a = strings.TrimSpace(a); a != "" {
			to = append(to, a)
		}
	}
	return to
}

func buildMessage(cfg RequestInfo, event, msg string) []byte {
	now := time.Now()
	subject := fmt.Sprintf("gocontrol %s: %s", event, cfg.Name)
	body := fmt.Sprintf("%s\n\n%s\n%s\n\nCheck: %s %s\nTime: %s\n",
		subject, msg, strings.Repeat("-", 40), cfg.Type, cfg.target(), now.Format(time.RFC1123Z))

	var b strings.Builder
	headers := [][2]string{
		{"From", cfg.SMTPEmail},
		{"To", strings.Join(recipients(cfg), ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", subject)},
		{"Date", now.Format(time.RFC1123Z)},
		{"Message-ID", fmt.Sprintf("<%d.%d@%s>", now.UnixNano(), rand.Uint32(), cfg.SMTPHost)},
		{"MIME-Version", "1.0"},
		{"Content-Type", `text/plain; charset="utf-8"`},
		{"Content-Transfer-Encoding", "base64"},
	}
	for _, h := range headers {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return []byte(b.String())
}

// sendEmail is smtp.SendMail with a time limit, so a stuck mail server
// cannot hang the sender forever.
func sendEmail(cfg RequestInfo, event, msg string) error {
	addr := net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort))
	conn, err := net.DialTimeout("tcp", addr, smtpTimeout)
	if err != nil {
		return err
	}
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		conn.Close()
		return err
	}
	c, err := smtp.NewClient(conn, cfg.SMTPHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()

	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: cfg.SMTPHost}); err != nil {
			return err
		}
	}
	if cfg.SMTPUsername != "" {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(smtp.PlainAuth("", cfg.SMTPUsername, cfg.SMTPPassword, cfg.SMTPHost)); err != nil {
				return err
			}
		}
	}
	if err := c.Mail(cfg.SMTPEmail); err != nil {
		return err
	}
	for _, to := range recipients(cfg) {
		if err := c.Rcpt(to); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(buildMessage(cfg, event, msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
