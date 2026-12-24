package main

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed templates static
var files embed.FS

const (
	sessionCookie = "session"
	flashCookie   = "flash"
	themeCookie   = "theme"
	sessionLength = 90 * 24 * time.Hour // long, so that scanning a QR code rarely asks for a password
)

type App struct {
	store   *Store
	catalog *CatalogFile
	mail    *Mailer
	baseURL string
	dataDir string
	pages   map[string]*template.Template
	logins  loginLimiter

	printing    sync.Mutex // one print at a time
	dialPrinter func(net.HardwareAddr) (io.WriteCloser, error)
}

func newApp(store *Store, catalog *CatalogFile, mail *Mailer, baseURL, dataDir string) (*App, error) {
	a := &App{store: store, catalog: catalog, mail: mail, baseURL: baseURL, dataDir: dataDir, dialPrinter: dialPrinter,
		pages: map[string]*template.Template{}, logins: loginLimiter{failures: map[string][]time.Time{}}}
	funcs := template.FuncMap{
		"money":  func(m Money) string { return m.String() + "\u00a0" + a.catalog.Get().Currency },
		"signed": func(m Money) string { return m.Signed() + "\u00a0" + a.catalog.Get().Currency },
		"plural": plural,
		"when":   func(t time.Time) string { return t.Local().Format("2. 1. 2006 15:04") },
		"clock":  func(t time.Time) string { return t.Local().Format("15:04") },
		"span":   formatSpan,
		"length": formatDuration,
		"minute": formatInput,
		"day":    formatDay,
		"input": func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return formatInput(*t)
		},
	}
	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		base := filepath.Base(name)
		if base == "layout.html" || base == "parts.html" {
			continue
		}
		t, err := template.New(base).Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/parts.html", name)
		if err != nil {
			return nil, err
		}
		a.pages[strings.TrimSuffix(base, ".html")] = t
	}
	return a, nil
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(files))
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.user(a.logout))

	mux.HandleFunc("GET /{$}", a.user(a.home))
	mux.HandleFunc("POST /arrive", a.user(a.arrive))
	mux.HandleFunc("POST /depart", a.user(a.depart))
	mux.HandleFunc("GET /history", a.user(a.history))
	mux.HandleFunc("GET /tx/{id}", a.user(a.receipt))
	mux.HandleFunc("POST /tx/{id}/undo", a.user(a.undo))
	mux.HandleFunc("GET /mlsnik", a.user(a.mlsnik))
	mux.HandleFunc("GET /buy/{kind}", a.user(a.buyPage))
	mux.HandleFunc("POST /buy/{kind}", a.user(a.buy))
	mux.HandleFunc("GET /sauna", a.user(a.sauna))
	mux.HandleFunc("GET /sauna/enter", a.user(a.saunaEnterPage))
	mux.HandleFunc("POST /sauna/enter", a.user(a.saunaEnter))
	mux.HandleFunc("POST /sauna/leave", a.user(a.saunaLeave))
	mux.HandleFunc("POST /sauna/heat", a.user(a.saunaTurnOn))
	mux.HandleFunc("POST /sauna/heat/time", a.user(a.saunaSetHeat))
	mux.HandleFunc("POST /sauna/heat/cancel", a.user(a.saunaCancelHeat))
	mux.HandleFunc("GET /sauna/new", a.user(a.saunaNew))
	mux.HandleFunc("POST /sauna/new", a.user(a.saunaAdd))
	mux.HandleFunc("GET /sauna/visits/{id}", a.user(a.saunaVisit))
	mux.HandleFunc("POST /sauna/visits/{id}", a.user(a.saunaSave))
	mux.HandleFunc("POST /sauna/visits/{id}/remove", a.user(a.saunaRemove))
	mux.HandleFunc("GET /lunch", a.user(a.lunch))
	mux.HandleFunc("POST /lunch/book", a.user(a.lunchBook))
	mux.HandleFunc("POST /lunch/cancel", a.user(a.lunchCancel))
	mux.HandleFunc("GET /split", a.user(a.splitPage))
	mux.HandleFunc("POST /split", a.user(a.split))
	mux.HandleFunc("GET /orders", a.user(a.orders))
	mux.HandleFunc("POST /orders", a.user(a.orderAdd))
	mux.HandleFunc("POST /orders/bought", a.user(a.ordersBought))
	mux.HandleFunc("POST /orders/delete", a.user(a.orderDelete))
	mux.HandleFunc("POST /orders/return", a.user(a.orderReturn))
	mux.HandleFunc("GET /account", a.user(a.account))
	mux.HandleFunc("POST /account", a.user(a.accountSave))
	mux.HandleFunc("POST /account/password", a.user(a.accountPassword))
	mux.HandleFunc("POST /account/theme", a.user(a.accountTheme))
	mux.HandleFunc("POST /account/remove", a.user(a.accountRemove))

	mux.HandleFunc("GET /qr/bezinka/{code}", a.user(a.scan(a.scanBezinka)))
	mux.HandleFunc("GET /qr/arrive", a.user(a.scan(a.arrive)))
	mux.HandleFunc("GET /qr/depart", a.user(a.scan(a.depart)))
	mux.HandleFunc("GET /qr/lunch", a.user(a.scan(a.scanLunch)))
	mux.HandleFunc("GET /qr/sauna/heat", a.user(a.scan(a.saunaTurnOn)))
	mux.HandleFunc("GET /qr/sauna/enter", a.user(a.scan(a.saunaEnter)))
	mux.HandleFunc("GET /qr/sauna/leave", a.user(a.scan(a.saunaLeave)))

	mux.HandleFunc("GET /admin", a.admin(a.adminUsers))
	mux.HandleFunc("GET /admin/mlsnik", a.admin(a.adminMlsnik))
	mux.HandleFunc("POST /admin/mlsnik", a.admin(a.adminSaveItems("mlsnik")))
	mux.HandleFunc("POST /admin/mlsnik/new", a.admin(a.adminAddItem("mlsnik")))
	mux.HandleFunc("GET /admin/lunches", a.admin(a.adminLunches))
	mux.HandleFunc("POST /admin/lunches", a.admin(a.adminSaveLunches))
	mux.HandleFunc("POST /admin/lunches/new", a.admin(a.adminAddLunch))
	mux.HandleFunc("POST "+drinksAction, a.admin(a.adminSaveItems("bezinka")))
	mux.HandleFunc("POST "+drinksAction+"/new", a.admin(a.adminAddItem("bezinka")))
	mux.HandleFunc("POST /admin/mlsnik/lunch", a.admin(a.adminLunchPrice))
	mux.HandleFunc("POST /admin/mlsnik/sauna", a.admin(a.adminSaunaPrice))
	mux.HandleFunc("GET /admin/transactions", a.admin(a.adminTransactions))
	mux.HandleFunc("POST /admin/reset", a.admin(a.adminReset))
	mux.HandleFunc("GET /admin/transactions/{id}", a.admin(a.adminEditTransaction))
	mux.HandleFunc("POST /admin/transactions/{id}", a.admin(a.adminSaveTransaction))
	mux.HandleFunc("POST /admin/transactions/{id}/remove", a.admin(a.adminRemoveTransaction))
	mux.HandleFunc("GET /admin/qr", a.admin(a.adminQR))
	mux.HandleFunc("GET /admin/qr/label.png", a.admin(a.adminLabel))
	mux.HandleFunc("POST /admin/qr/print", a.admin(a.adminPrint))
	mux.HandleFunc("GET /admin/users/new", a.admin(a.adminNewUser))
	mux.HandleFunc("POST /admin/users/new", a.admin(a.adminCreateUser))
	mux.HandleFunc("GET /admin/users/{id}", a.admin(a.adminUser))
	mux.HandleFunc("POST /admin/users/{id}", a.admin(a.adminSaveUser))
	mux.HandleFunc("POST /admin/users/{id}/password", a.admin(a.adminPassword))
	mux.HandleFunc("POST /admin/users/{id}/transaction", a.admin(a.adminTransaction))
	mux.HandleFunc("POST /admin/users/{id}/remove", a.admin(a.adminRemoveUser))

	mux.HandleFunc("/", a.user(func(http.ResponseWriter, *http.Request, *User) error { return errNotFound }))

	csrf := http.NewCrossOriginProtection()
	if err := csrf.AddTrustedOrigin(a.baseURL); err != nil {
		log.Printf("BASE_URL: %v", err)
	}
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Požadavek přišel z jiné stránky, a proto byl odmítnut.", http.StatusForbidden)
	}))
	return csrf.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	}))
}

// ---- handlers and errors ----

type handler func(w http.ResponseWriter, r *http.Request, u *User) error

// userError is a problem the user can understand and fix.
type userError string

func (e userError) Error() string { return string(e) }

func (a *App) user(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := a.currentUser(r)
		if errors.Is(err, errNotFound) {
			target := "/login"
			if r.Method == http.MethodGet && r.URL.Path != "/" {
				target += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
		if err == nil {
			err = h(w, r, u)
		}
		if err != nil {
			a.fail(w, r, u, err)
		}
	}
}

func (a *App) admin(h handler) http.HandlerFunc {
	return a.user(func(w http.ResponseWriter, r *http.Request, u *User) error {
		if !u.IsAdmin {
			return errNotFound
		}
		return h(w, r, u)
	})
}

func (a *App) fail(w http.ResponseWriter, r *http.Request, u *User, err error) {
	status, message := http.StatusInternalServerError, "Něco se pokazilo. Zkus to prosím znovu."
	var ue userError
	switch {
	case errors.As(err, &ue):
		status, message = http.StatusBadRequest, ue.Error()
	case errors.Is(err, errNotFound):
		status, message = http.StatusNotFound, "Tahle stránka neexistuje."
	default:
		log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	}
	if err := a.render(w, r, u, status, "error", "Chyba", message); err != nil {
		http.Error(w, message, status)
	}
}

func (a *App) currentUser(r *http.Request) (*User, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, errNotFound
	}
	return a.store.SessionUser(r.Context(), c.Value)
}

// ---- rendering ----

type Page struct {
	Title string
	Path  string
	User  *User  // nil when logged out
	Theme string // "light", "dark", or empty to follow the device
	Flash *Flash
	Data  any
}

type Flash struct {
	Bad  bool
	Text string
}

func (a *App) render(w http.ResponseWriter, r *http.Request, u *User, status int, name, title string, data any) error {
	p := Page{Title: title, Path: r.URL.Path, User: u, Data: data, Theme: theme(r), Flash: a.takeFlash(w, r)}
	var b bytes.Buffer
	if err := a.pages[name].ExecuteTemplate(&b, "layout.html", p); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	b.WriteTo(w)
	return nil
}

func (a *App) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		Secure: strings.HasPrefix(a.baseURL, "https:"), SameSite: http.SameSiteLaxMode})
}

// theme is remembered per device, so it also applies to the login page.
func theme(r *http.Request) string {
	if c, err := r.Cookie(themeCookie); err == nil && (c.Value == "light" || c.Value == "dark") {
		return c.Value
	}
	return ""
}

func (a *App) takeFlash(w http.ResponseWriter, r *http.Request) *Flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	a.setCookie(w, flashCookie, "", -1)
	kind, text, _ := strings.Cut(c.Value, ".")
	b, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return nil
	}
	return &Flash{Bad: kind == "bad", Text: string(b)}
}

// redirect sends the browser to another page, which will show the message, if any.
func (a *App) redirect(w http.ResponseWriter, r *http.Request, to, message string) error {
	return a.redirectFlash(w, r, to, "ok", message)
}

func (a *App) redirectBad(w http.ResponseWriter, r *http.Request, to, message string) error {
	return a.redirectFlash(w, r, to, "bad", message)
}

func (a *App) redirectFlash(w http.ResponseWriter, r *http.Request, to, kind, message string) error {
	if message != "" {
		a.setCookie(w, flashCookie, kind+"."+base64.RawURLEncoding.EncodeToString([]byte(message)), 60)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

// ---- form input ----

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, errNotFound
	}
	return id, nil
}

// formText reads a trimmed single-line field and refuses overlong input.
func formText(r *http.Request, field, label string, required bool) (string, error) {
	s := strings.Join(strings.Fields(r.FormValue(field)), " ")
	if s == "" && required {
		return "", userError("Vyplň pole „" + label + "“.")
	}
	if len([]rune(s)) > 200 {
		return "", userError("Text v poli „" + label + "“ je moc dlouhý.")
	}
	return s, nil
}

func formTime(r *http.Request, field, label string) (*time.Time, error) {
	s := r.FormValue(field)
	if s == "" {
		return nil, nil
	}
	t, err := time.ParseInLocation("2006-01-02T15:04", s, time.Local)
	if err != nil {
		return nil, userError("V poli „" + label + "“ není platné datum a čas.")
	}
	return &t, nil
}

func checkPassword(p string) error {
	if len([]rune(p)) < 8 {
		return userError("Heslo musí mít aspoň 8 znaků.")
	}
	if len(p) > 1000 {
		return userError("Heslo je moc dlouhé.")
	}
	return nil
}

// ---- login ----

// loginLimiter slows down password guessing: ten failures per email in 15 minutes.
type loginLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func (l *loginLimiter) blocked(email string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := time.Now().Add(-15 * time.Minute)
	for key, times := range l.failures {
		for len(times) > 0 && times[0].Before(cutoff) {
			times = times[1:]
		}
		if len(times) == 0 {
			delete(l.failures, key)
		} else {
			l.failures[key] = times
		}
	}
	return len(l.failures[email]) >= 10
}

func (l *loginLimiter) failed(email string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failures[email] = append(l.failures[email], time.Now())
}

type loginData struct{ Email, Next, Error string }

// localPath keeps redirects after login inside this app.
func localPath(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host != "" || u.Scheme != "" || !strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n\t") {
		return "/"
	}
	return s
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	next := localPath(r.FormValue("next"))
	if _, err := a.currentUser(r); err == nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if err := a.render(w, r, nil, http.StatusOK, "login", "Přihlášení", loginData{Next: next}); err != nil {
		a.fail(w, r, nil, err)
	}
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	d := loginData{Email: strings.TrimSpace(r.FormValue("email")), Next: localPath(r.FormValue("next"))}
	key := strings.ToLower(d.Email)
	reject := func(status int, message string) {
		d.Error = message
		if err := a.render(w, r, nil, status, "login", "Přihlášení", d); err != nil {
			a.fail(w, r, nil, err)
		}
	}
	if a.logins.blocked(key) {
		reject(http.StatusTooManyRequests, "Příliš mnoho pokusů. Zkus to znovu za 15 minut.")
		return
	}
	u, err := a.store.UserByEmail(r.Context(), d.Email)
	if errors.Is(err, errNotFound) {
		u = &User{PasswordHash: dummyHash()} // spend the same time as for a real account
	} else if err != nil {
		a.fail(w, r, nil, err)
		return
	}
	if !u.CheckPassword(r.FormValue("password")) || u.ID == 0 {
		a.logins.failed(key)
		reject(http.StatusUnauthorized, "E-mail nebo heslo není správné.")
		return
	}
	if err := a.startSession(w, r, u.ID); err != nil {
		a.fail(w, r, nil, err)
		return
	}
	http.Redirect(w, r, d.Next, http.StatusSeeOther)
}

var dummyHash = sync.OnceValue(func() string {
	h, err := hashPassword(0, rand.Text())
	if err != nil {
		panic(err)
	}
	return h
})

func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	token := rand.Text()
	if err := a.store.CreateSession(r.Context(), token, userID, time.Now().Add(sessionLength)); err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, token, int(sessionLength/time.Second))
	return nil
}

func (a *App) logout(w http.ResponseWriter, r *http.Request, u *User) error {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return err
	}
	if err := a.store.DeleteSession(r.Context(), c.Value); err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, "", -1)
	return a.redirect(w, r, "/login", "")
}

// plural picks the Czech form: 1 položka, 2 položky, 5 položek.
func plural(n int, one, few, many string) string {
	switch {
	case n == 1:
		return one
	case n >= 2 && n <= 4:
		return few
	}
	return many
}

func txPath(id int64) string { return fmt.Sprintf("/tx/%d", id) }
