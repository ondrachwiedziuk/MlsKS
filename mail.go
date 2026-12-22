package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/wneessen/go-mail"
)

// Mailer sends mail over SMTP. Without SMTP_HOST it prints messages to the log instead,
// which is meant for development only, because the messages contain passwords.
type Mailer struct {
	host, user, password, from string
	port                       int
}

func mailerFromEnv() (*Mailer, error) {
	m := &Mailer{
		host:     os.Getenv("SMTP_HOST"),
		user:     os.Getenv("SMTP_USER"),
		password: os.Getenv("SMTP_PASSWORD"),
		from:     os.Getenv("SMTP_FROM"),
		port:     587,
	}
	if m.host == "" {
		log.Print("SMTP_HOST is not set: mails, including passwords, are printed here instead of being sent")
		return m, nil
	}
	if p := os.Getenv("SMTP_PORT"); p != "" {
		var err error
		if m.port, err = strconv.Atoi(p); err != nil {
			return nil, fmt.Errorf("SMTP_PORT: %w", err)
		}
	}
	if m.from == "" {
		m.from = m.user
	}
	return m, mail.NewMsg().From(m.from)
}

func (m *Mailer) Send(ctx context.Context, to, subject, body string) error {
	if m.host == "" {
		log.Printf("mail to %s: %s\n%s", to, subject, body)
		return nil
	}
	msg := mail.NewMsg()
	if err := msg.From(m.from); err != nil {
		return err
	}
	if err := msg.To(to); err != nil {
		return err
	}
	msg.Subject(subject)
	msg.SetBodyString(mail.TypeTextPlain, body)

	// Port 465 speaks TLS from the start, the others upgrade with STARTTLS.
	// A mail server on this machine may do without encryption.
	opts := []mail.Option{mail.WithPort(m.port), mail.WithTimeout(15 * time.Second), mail.WithTLSPolicy(mail.TLSMandatory)}
	if m.port == 465 {
		opts = append(opts, mail.WithSSL())
	} else if m.host == "localhost" || m.host == "127.0.0.1" {
		opts = append(opts, mail.WithTLSPolicy(mail.TLSOpportunistic))
	}
	if m.user != "" {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthAutoDiscover), mail.WithUsername(m.user), mail.WithPassword(m.password))
	}
	client, err := mail.NewClient(m.host, opts...)
	if err != nil {
		return err
	}
	return client.DialAndSendWithContext(ctx, msg)
}

func (a *App) mailPassword(ctx context.Context, subject, name, email, password string) error {
	return a.mail.Send(ctx, email, subject, fmt.Sprintf(`Hello %s,

here is how you log in to MlsKS:

Address:  %s
Email:    %s
Password: %s

Please change the password after you log in:
%s
`, name, a.baseURL, email, password, a.link("/account")))
}

func (a *App) link(path string) string {
	s, _ := url.JoinPath(a.baseURL, path)
	return s
}
