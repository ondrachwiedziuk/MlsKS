package main

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"html/template"
	"image"
	"image/png"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
)

func (a *App) adminUsers(w http.ResponseWriter, r *http.Request, u *User) error {
	users, err := a.store.Users(r.Context())
	if err != nil {
		return err
	}
	var total Money
	here := 0
	for _, p := range users {
		total += p.Balance
		if p.Here() {
			here++
		}
	}
	return a.render(w, r, u, 200, "admin_users", "Users", struct {
		Users []*User
		Total Money
		Here  int
	}{users, total, here})
}

func (a *App) adminTransactions(w http.ResponseWriter, r *http.Request, u *User) error {
	d, err := a.loadHistory(r, 0)
	if err != nil {
		return err
	}
	return a.render(w, r, u, 200, "admin_transactions", "Transactions", d)
}

type newUserData struct{ Name, Email, Password, Error string }

func (a *App) adminNewUser(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.render(w, r, u, 200, "admin_new", "Create user", newUserData{Password: suggestPassword()})
}

func suggestPassword() string {
	s := strings.ToLower(rand.Text())
	return s[:4] + "-" + s[4:8] + "-" + s[8:12]
}

func (a *App) adminCreateUser(w http.ResponseWriter, r *http.Request, u *User) error {
	d := newUserData{Name: r.PostFormValue("name"), Email: r.PostFormValue("email"), Password: r.PostFormValue("password")}
	id, name, email, err := a.createUser(r, d.Password)
	var ue userError
	if errors.As(err, &ue) {
		d.Error = ue.Error()
		return a.render(w, r, u, http.StatusBadRequest, "admin_new", "Create user", d)
	}
	if err != nil {
		return err
	}
	to := fmt.Sprintf("/admin/users/%d", id)
	if err := a.mailPassword(r.Context(), "Your MlsKS account", name, email, d.Password); err != nil {
		log.Printf("mail to user %d: %v", id, err)
		return a.redirectBad(w, r, to, "The account was created, but the email could not be sent. Set a new password below to try again.")
	}
	return a.redirect(w, r, to, "Account created and the password sent to "+email+".")
}

func (a *App) createUser(r *http.Request, password string) (id int64, name, email string, err error) {
	if name, err = formText(r, "name", "The name", true); err != nil {
		return
	}
	if email, err = formEmail(r); err != nil {
		return
	}
	if err = checkPassword(password); err != nil {
		return
	}
	id, err = a.store.CreateUser(r.Context(), name, email, password, false)
	if errors.Is(err, errEmailUsed) {
		err = userError(capitalize(err.Error()) + ".")
	}
	return
}

// target loads the user an admin page is about, and the address of that page.
func (a *App) target(r *http.Request) (*User, string, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, "", err
	}
	p, err := a.store.User(r.Context(), id)
	return p, fmt.Sprintf("/admin/users/%d", id), err
}

func (a *App) adminUser(w http.ResponseWriter, r *http.Request, u *User) error {
	p, _, err := a.target(r)
	if err != nil {
		return err
	}
	h, err := a.loadHistory(r, p.ID)
	if err != nil {
		return err
	}
	return a.render(w, r, u, 200, "admin_user", p.Name, struct {
		Person   *User
		Password string
		historyData
	}{p, suggestPassword(), h})
}

func (a *App) adminSaveUser(w http.ResponseWriter, r *http.Request, u *User) error {
	p, page, err := a.target(r)
	if err != nil {
		return err
	}
	if err := readInfo(r, p); err != nil {
		return a.problem(w, r, page, err)
	}
	p.IsAdmin = r.PostFormValue("admin") == "yes"
	if err := a.saveInfo(r, p); err != nil {
		return a.problem(w, r, page, err)
	}
	if p.ID == u.ID && !p.IsAdmin {
		page = "/"
	}
	return a.redirect(w, r, page, "Saved.")
}

func (a *App) adminPassword(w http.ResponseWriter, r *http.Request, u *User) error {
	p, page, err := a.target(r)
	if err != nil {
		return err
	}
	password := r.PostFormValue("password")
	if err := checkPassword(password); err != nil {
		return a.problem(w, r, page, err)
	}
	if err := a.store.SetPassword(r.Context(), p.ID, password); err != nil {
		return err
	}
	if p.ID == u.ID {
		if err := a.startSession(w, r, u.ID); err != nil {
			return err
		}
	}
	if r.PostFormValue("send") != "yes" {
		return a.redirect(w, r, page, "Password changed.")
	}
	if err := a.mailPassword(r.Context(), "Your new MlsKS password", p.Name, p.Email, password); err != nil {
		log.Printf("mail to user %d: %v", p.ID, err)
		return a.redirectBad(w, r, page, "The password was changed, but the email could not be sent.")
	}
	return a.redirect(w, r, page, "Password changed and sent to "+p.Email+".")
}

func (a *App) adminTransaction(w http.ResponseWriter, r *http.Request, u *User) error {
	p, page, err := a.target(r)
	if err != nil {
		return err
	}
	amount, err := ParseMoney(strings.TrimSpace(r.PostFormValue("amount")))
	if err != nil {
		return a.redirectBad(w, r, page, capitalize(err.Error())+".")
	}
	if amount == 0 {
		return a.redirectBad(w, r, page, "Enter an amount.")
	}
	name, err := formText(r, "name", "The name", false)
	if err != nil {
		return a.problem(w, r, page, err)
	}
	description, err := formText(r, "description", "The description", false)
	if err != nil {
		return a.problem(w, r, page, err)
	}
	fallback := "Payment received"
	switch r.PostFormValue("direction") {
	case "credit":
	case "charge":
		amount, fallback = -amount, "Charge"
	default:
		return a.redirectBad(w, r, page, "Choose whether to add or charge the amount.")
	}
	_, err = a.store.AddTransaction(r.Context(), Transaction{UserID: p.ID, Kind: "admin", Admin: true,
		Name: cmp.Or(name, fallback), Description: description, Amount: amount})
	if err != nil {
		return err
	}
	return a.redirect(w, r, page, "Transaction added.")
}

func (a *App) adminRemoveUser(w http.ResponseWriter, r *http.Request, u *User) error {
	p, page, err := a.target(r)
	if err != nil {
		return err
	}
	if r.PostFormValue("sure") != "yes" {
		return a.redirectBad(w, r, page, "Tick the box to confirm the removal.")
	}
	if err := a.store.RemoveUser(r.Context(), p.ID); errors.Is(err, errLastAdmin) {
		return a.redirectBad(w, r, page, capitalize(err.Error())+".")
	} else if err != nil {
		return err
	}
	return a.redirect(w, r, "/admin", p.Name+" was removed.")
}

// ---- QR codes to print ----

type qrCode struct {
	Title, Note string
	Path        string // also identifies the code in forms
	URL         string
	SVG         template.HTML
}

func (a *App) qrCodes() []qrCode {
	c := a.catalog.Get()
	price := func(m Money) string { return m.String() + " " + c.Currency }
	codes := []qrCode{
		{Title: "Arrival", Note: "Scan when you arrive", Path: "/qr/arrive"},
		{Title: "Departure", Note: "Scan when you leave the event", Path: "/qr/depart"},
	}
	for _, it := range c.Bezinka {
		codes = append(codes, qrCode{Title: it.Name, Note: price(it.Price), Path: "/qr/bezinka/" + url.PathEscape(it.Code)})
	}
	codes = append(codes,
		qrCode{Title: "Sauna – enter", Note: price(c.SaunaPerHour) + " per hour", Path: "/qr/sauna/enter"},
		qrCode{Title: "Sauna – leave", Note: "Scan when you leave", Path: "/qr/sauna/leave"},
		qrCode{Title: "Lunch", Note: price(c.LunchPrice), Path: "/qr/lunch"})
	for i := range codes {
		codes[i].URL = a.link(codes[i].Path)
	}
	return codes
}

func (a *App) adminQR(w http.ResponseWriter, r *http.Request, u *User) error {
	codes := a.qrCodes()
	for i := range codes {
		var err error
		if codes[i].SVG, err = qrSVG(codes[i].URL); err != nil {
			return err
		}
	}
	printers, err := loadPrinters(a.dataDir)
	if err != nil {
		log.Print(err)
	}
	return a.render(w, r, u, 200, "admin_qr", "QR codes", struct {
		Codes    []qrCode
		Printers []Printer
		Broken   bool
		Selected string
	}{codes, printers, err != nil, r.FormValue("printer")})
}

// adminLabel is the picture of one label, for printing from another computer.
func (a *App) adminLabel(w http.ResponseWriter, r *http.Request, u *User) error {
	for _, c := range a.qrCodes() {
		if c.Path == r.FormValue("code") {
			img, err := drawLabel(c)
			if err != nil {
				return err
			}
			w.Header().Set("Content-Type", "image/png")
			return png.Encode(w, img)
		}
	}
	return errNotFound
}

// adminPrint prints one label, or all of them, on a label printer.
func (a *App) adminPrint(w http.ResponseWriter, r *http.Request, u *User) error {
	name, code := r.PostFormValue("printer"), r.PostFormValue("code")
	page := "/admin/qr?printer=" + url.QueryEscape(name)
	printers, err := loadPrinters(a.dataDir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(printers, func(p Printer) bool { return p.Name == name })
	if i < 0 {
		return a.redirectBad(w, r, "/admin/qr", "Choose a printer.")
	}
	var labels []*image.Paletted
	for _, c := range a.qrCodes() {
		if code == "all" || code == c.Path {
			img, err := drawLabel(c)
			if err != nil {
				return err
			}
			labels = append(labels, img)
		}
	}
	if len(labels) == 0 {
		return userError("This QR code does not exist any more.")
	}
	if !a.printing.TryLock() {
		return a.redirectBad(w, r, page, "Another label is being printed. Try again in a moment.")
	}
	defer a.printing.Unlock()
	// Printing takes longer than the time limit for ordinary pages.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Minute)); err != nil {
		return err
	}
	conn, err := a.dialPrinter(printers[i].mac)
	if err == nil {
		err = errors.Join(sendLabels(conn, labels), conn.Close())
	}
	if err != nil {
		log.Printf("printing on %s: %v", name, err)
		return a.redirectBad(w, r, page, "Printing on "+name+" failed. The printer has to be on, near the computer where MlsKS runs, and paired with it.")
	}
	return a.redirect(w, r, page, "Sent to "+name+".")
}

// qrSVG draws the code as one path; the bitmap already has the quiet zone around it.
func qrSVG(text string) (template.HTML, error) {
	q, err := qrcode.New(text, qrcode.Medium)
	if err != nil {
		return "", err
	}
	bitmap := q.Bitmap()
	var path strings.Builder
	for y, row := range bitmap {
		for x, dark := range row {
			if dark {
				fmt.Fprintf(&path, "M%d %dh1v1h-1z", x, y)
			}
		}
	}
	return template.HTML(fmt.Sprintf(`<svg viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="QR code"><path fill="#fff" d="M0 0h%[1]dv%[1]dH0z"/><path d="%[3]s"/></svg>`,
		len(bitmap), len(bitmap), path.String())), nil
}
