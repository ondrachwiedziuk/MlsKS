package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/template"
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
	msg, err := m.message(to, subject, body)
	if err != nil {
		return err
	}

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

// explain describes a failure to an admin, who may have no access to the log.
func (m *Mailer) explain(err error) string {
	reason := []rune(strings.Join(strings.Fields(err.Error()), " "))
	if len(reason) > 500 { // it travels in a cookie
		reason = append(reason[:500], '…')
	}
	s := fmt.Sprintf(" Důvod: %s (server %s, port %d, odesílatel %s)", string(reason), m.host, m.port, m.from)
	if m.password != "" {
		s = strings.ReplaceAll(s, m.password, "***")
	}
	return s
}

func (m *Mailer) message(to, subject, body string) (*mail.Msg, error) {
	msg := mail.NewMsg()
	if err := msg.From(m.from); err != nil {
		return nil, err
	}
	if err := msg.To(to); err != nil {
		return nil, err
	}
	msg.Subject(subject)
	msg.SetBodyString(mail.TypeTextPlain, body)
	return msg, nil
}

// It is plain text, so nothing is escaped.
var welcomeText = template.Must(template.ParseFS(files, "templates/welcome.txt"))

// welcomeMail is the first mail a new user gets.
func (a *App) welcomeMail(ctx context.Context, name, email, password string) (string, error) {
	lunch, err := a.store.Price(ctx, lunchPrice)
	if err != nil {
		return "", err
	}
	sauna, err := a.store.Price(ctx, saunaPrice)
	if err != nil {
		return "", err
	}
	currency := " " + a.catalog.Get().Currency
	var b strings.Builder
	err = welcomeText.Execute(&b, map[string]string{"Name": name, "Email": email, "Password": password,
		"Address": a.baseURL + "/", "Lunch": lunch.String() + currency, "Sauna": sauna.String() + currency})
	return b.String(), err
}

func (a *App) mailWelcome(ctx context.Context, name, email, password string) error {
	body, err := a.welcomeMail(ctx, name, email, password)
	if err != nil {
		return err
	}
	return a.mail.Send(ctx, email, "Tvůj účet v MlsKS", body)
}

// mailPassword tells an existing user the password that an admin set.
func (a *App) mailPassword(ctx context.Context, subject, email, password string) error {
	return a.mail.Send(ctx, email, subject, fmt.Sprintf(`Ahoj,

takhle se přihlásíš do MlsKS:

Adresa: %s
E-mail: %s
Heslo:  %s

Po přihlášení si prosím heslo změň:
%s
`, a.baseURL, email, password, a.link("/account")))
}

func (a *App) link(path string) string {
	s, _ := url.JoinPath(a.baseURL, path)
	return s
}
