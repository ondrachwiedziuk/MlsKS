package main

import (
	"cmp"
	"context"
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
	"strconv"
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
	return a.render(w, r, u, 200, "admin_users", "Uživatelé", struct {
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
	return a.render(w, r, u, 200, "admin_transactions", "Transakce", d)
}

type newUserData struct{ Name, Email, Password, Error string }

func (a *App) adminNewUser(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.render(w, r, u, 200, "admin_new", "Nový uživatel", newUserData{Password: suggestPassword()})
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
		return a.render(w, r, u, http.StatusBadRequest, "admin_new", "Nový uživatel", d)
	}
	if err != nil {
		return err
	}
	to := fmt.Sprintf("/admin/users/%d", id)
	if err := a.mailWelcome(r.Context(), name, email, d.Password); err != nil {
		log.Printf("mail to user %d: %v", id, err)
		return a.redirectBad(w, r, to, "Účet je vytvořený, ale e-mail se nepodařilo odeslat. Zkus to znovu tím, že níže nastavíš nové heslo."+a.mail.explain(err))
	}
	return a.redirect(w, r, to, "Účet je vytvořený a heslo odeslané na "+email+".")
}

func (a *App) createUser(r *http.Request, password string) (id int64, name, email string, err error) {
	if name, err = formText(r, "name", "Jméno", true); err != nil {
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
	return a.redirect(w, r, page, "Uloženo.")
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
		return a.redirect(w, r, page, "Heslo je změněné.")
	}
	if err := a.mailPassword(r.Context(), "Nové heslo do MlsKS", p.Email, password); err != nil {
		log.Printf("mail to user %d: %v", p.ID, err)
		return a.redirectBad(w, r, page, "Heslo je změněné, ale e-mail se nepodařilo odeslat."+a.mail.explain(err))
	}
	return a.redirect(w, r, page, "Heslo je změněné a odeslané na "+p.Email+".")
}

func (a *App) adminTransaction(w http.ResponseWriter, r *http.Request, u *User) error {
	p, page, err := a.target(r)
	if err != nil {
		return err
	}
	amount, err := formAmount(r)
	if err != nil {
		return a.problem(w, r, page, err)
	}
	name, err := formText(r, "name", "Název", false)
	if err != nil {
		return a.problem(w, r, page, err)
	}
	description, err := formText(r, "description", "Popis", false)
	if err != nil {
		return a.problem(w, r, page, err)
	}
	fallback := "Přijatá platba"
	if amount < 0 {
		fallback = "Naúčtovaná částka"
	}
	_, err = a.store.AddTransaction(r.Context(), Transaction{UserID: p.ID, Kind: "admin", Admin: true,
		Name: cmp.Or(name, fallback), Description: description, Amount: amount})
	if err != nil {
		return err
	}
	return a.redirect(w, r, page, "Transakce je přidaná.")
}

// formAmount reads an amount to credit or charge; a charge is negative.
func formAmount(r *http.Request) (Money, error) {
	amount, err := ParseMoney(strings.TrimSpace(r.PostFormValue("amount")))
	if err != nil {
		return 0, userError(capitalize(err.Error()) + ".")
	}
	if amount == 0 {
		return 0, userError("Zadej částku.")
	}
	switch r.PostFormValue("direction") {
	case "credit":
		return amount, nil
	case "charge":
		return -amount, nil
	}
	return 0, userError("Vyber, jestli částku připsat, nebo naúčtovat.")
}

func (a *App) adminReset(w http.ResponseWriter, r *http.Request, u *User) error {
	if !u.CheckPassword(r.PostFormValue("current")) {
		return a.redirectBad(w, r, "/admin/transactions", "Heslo není správné. Nic se nesmazalo.")
	}
	n, err := a.store.Reset(r.Context())
	if err != nil {
		return err
	}
	log.Printf("admin %d reset the app and deleted all %d transactions", u.ID, n)
	return a.redirect(w, r, "/admin/transactions", fmt.Sprintf("Aplikace je vyresetovaná. Počet smazaných transakcí: %d.", n))
}

// ---- corrections of transactions ----

// editedTransaction loads the transaction. For a shared payment it is always the payer's part.
func (a *App) editedTransaction(r *http.Request) (t Transaction, shares []Transaction, err error) {
	id, err := pathID(r)
	if err != nil {
		return t, nil, err
	}
	if t, err = a.store.AnyTransaction(r.Context(), id); err != nil || !t.IsShared() {
		return t, nil, err
	}
	return a.store.SharedPayment(r.Context(), t.Ref)
}

func (a *App) adminEditTransaction(w http.ResponseWriter, r *http.Request, u *User) error {
	t, shares, err := a.editedTransaction(r)
	if err != nil {
		return err
	}
	if t.IsVisit {
		return a.redirect(w, r, fmt.Sprintf("/sauna/visits/%d", t.ID), "")
	}
	users, err := a.store.Users(r.Context())
	if err != nil {
		return err
	}
	d := struct {
		Transaction
		Users   []*User
		Size    Money // the amount without its sign
		In, Out []splitPerson
	}{Transaction: t, Users: users, Size: max(t.Amount, -t.Amount)}
	if !t.IsShared() {
		if !slices.ContainsFunc(users, func(p *User) bool { return p.ID == t.UserID }) {
			d.Users = append(d.Users, &User{ID: t.UserID, Name: t.UserName}) // a removed user
		}
		return a.render(w, r, u, 200, "admin_tx", "Upravit transakci", d)
	}
	for _, sh := range shares {
		d.In = append(d.In, splitPerson{ID: sh.UserID, Name: sh.UserName, Share: (-sh.Amount).String()})
	}
	for _, p := range users {
		if !slices.ContainsFunc(shares, func(sh Transaction) bool { return sh.UserID == p.ID }) {
			d.Out = append(d.Out, splitPerson{ID: p.ID, Name: p.Name})
		}
	}
	return a.render(w, r, u, 200, "admin_shared", "Upravit rozdělenou platbu", d)
}

func (a *App) adminSaveTransaction(w http.ResponseWriter, r *http.Request, u *User) error {
	t, _, err := a.editedTransaction(r)
	if err != nil {
		return err
	}
	if t.IsVisit {
		return errNotFound
	}
	if err := a.saveTransaction(r, t); errors.Is(err, errGone) {
		return a.redirectBad(w, r, r.URL.Path, capitalize(err.Error())+".")
	} else if err != nil {
		return a.problem(w, r, r.URL.Path, err)
	}
	log.Printf("admin %d edited transaction %d (was: user %d, %s, %s)", u.ID, t.ID, t.UserID, t.Name, t.Amount)
	return a.redirect(w, r, fmt.Sprintf("/admin/transactions/%d", t.ID), "Transakce je upravená.")
}

func (a *App) saveTransaction(r *http.Request, t Transaction) (err error) {
	if t.Name, err = formText(r, "name", "Název", true); err != nil {
		return err
	}
	if t.Description, err = formText(r, "description", "Popis", false); err != nil {
		return err
	}
	created, err := formTime(r, "created", "Datum")
	if err != nil {
		return err
	}
	if created == nil {
		return userError("Vyplň datum.")
	}
	if t.CreatedAt = keepSeconds(t.CreatedAt, *created); t.CreatedAt.After(time.Now()) {
		return userError("Datum nemůže být v budoucnosti.")
	}
	switch {
	case t.IsShared():
		shares, err := formShares(r)
		if err != nil {
			return err
		}
		return a.store.SaveShared(r.Context(), t, shares)
	case !t.NoMoney():
		if t.Amount, err = formAmount(r); err != nil {
			return err
		}
		if t.UserID, err = strconv.ParseInt(r.PostFormValue("user"), 10, 64); err != nil {
			return userError("Vyber uživatele.")
		}
	}
	return a.store.SaveTransaction(r.Context(), t)
}

// formShares reads the fields share_<user id>. Empty and zero shares are left out.
func formShares(r *http.Request) ([]Share, error) {
	if err := r.ParseForm(); err != nil {
		return nil, userError("Formulář se nepodařilo přečíst.")
	}
	var shares []Share
	var total Money
	for key := range r.PostForm {
		number, ok := strings.CutPrefix(key, "share_")
		value := strings.TrimSpace(r.PostForm.Get(key))
		if !ok || value == "" {
			continue
		}
		id, err := strconv.ParseInt(number, 10, 64)
		if err != nil {
			return nil, userError("Formulář není úplný. Začni prosím znovu.")
		}
		m, err := ParseMoney(value)
		if err != nil {
			return nil, userError(value + ": " + err.Error() + ".")
		}
		if m > 0 {
			total += m
			shares = append(shares, Share{id, m})
		}
	}
	if len(shares) == 0 {
		return nil, userError("Vyplň aspoň jeden podíl, nebo celou platbu odeber.")
	}
	if total > maxMoney {
		return nil, userError("Nejvyšší možná částka je " + maxMoney.String() + ".")
	}
	return shares, nil
}

func (a *App) adminRemoveTransaction(w http.ResponseWriter, r *http.Request, u *User) error {
	t, _, err := a.editedTransaction(r)
	if err != nil {
		return err
	}
	switch {
	case t.IsVisit:
		err = a.store.RemoveVisit(r.Context(), t.ID)
	case t.IsShared():
		err = a.store.RemoveShared(r.Context(), t.Ref)
	default:
		err = a.store.RemoveTransaction(r.Context(), t.ID)
	}
	if err != nil {
		return err
	}
	log.Printf("admin %d removed transaction %d (user %d, %s, %s)", u.ID, t.ID, t.UserID, t.Name, t.Amount)
	return a.redirect(w, r, "/admin/transactions", "Transakce je odebraná: "+t.Name+", "+t.UserName+".")
}

func (a *App) adminRemoveUser(w http.ResponseWriter, r *http.Request, u *User) error {
	p, page, err := a.target(r)
	if err != nil {
		return err
	}
	if r.PostFormValue("sure") != "yes" {
		return a.redirectBad(w, r, page, "Odebrání potvrď zaškrtnutím políčka.")
	}
	if err := a.store.RemoveUser(r.Context(), p.ID); errors.Is(err, errLastAdmin) {
		return a.redirectBad(w, r, page, capitalize(err.Error())+".")
	} else if err != nil {
		return err
	}
	return a.redirect(w, r, "/admin", "Účet je odebraný: "+p.Name+".")
}

// ---- QR codes to print ----

type qrCode struct {
	Title, Note string
	Path        string // also identifies the code in forms
	URL         string
	SVG         template.HTML
}

func (a *App) qrCodes(ctx context.Context) ([]qrCode, error) {
	c := a.catalog.Get()
	lunch, err := a.store.Price(ctx, lunchPrice)
	if err != nil {
		return nil, err
	}
	sauna, err := a.store.Price(ctx, saunaPrice)
	if err != nil {
		return nil, err
	}
	price := func(m Money) string { return m.String() + " " + c.Currency }
	codes := []qrCode{
		{Title: "Příjezd", Note: "Naskenuj, až dorazíš", Path: "/qr/arrive"},
		{Title: "Odjezd", Note: "Naskenuj, až budeš odjíždět", Path: "/qr/depart"},
	}
	drinks, err := a.store.Items(ctx, "bezinka")
	if err != nil {
		return nil, err
	}
	for _, it := range drinks {
		codes = append(codes, qrCode{Title: it.Name, Note: price(it.Price), Path: "/qr/bezinka/" + url.PathEscape(it.Code)})
	}
	codes = append(codes,
		qrCode{Title: "Sauna – zapnutí", Note: "Naskenuj, když ji zapínáš", Path: "/qr/sauna/heat"},
		qrCode{Title: "Sauna – vstup", Note: price(sauna) + "/h pro všechny dohromady", Path: "/qr/sauna/enter"},
		qrCode{Title: "Sauna – odchod", Note: "Naskenuj při odchodu", Path: "/qr/sauna/leave"},
		qrCode{Title: "Oběd", Note: price(lunch), Path: "/qr/lunch"})
	for i := range codes {
		codes[i].URL = a.link(codes[i].Path)
	}
	return codes, nil
}

func (a *App) adminQR(w http.ResponseWriter, r *http.Request, u *User) error {
	codes, err := a.qrCodes(r.Context())
	if err != nil {
		return err
	}
	for i := range codes {
		if codes[i].SVG, err = qrSVG(codes[i].URL); err != nil {
			return err
		}
	}
	printers, err := loadPrinters(a.dataDir)
	if err != nil {
		log.Print(err)
	}
	return a.render(w, r, u, 200, "admin_qr", "QR kódy", struct {
		Codes    []qrCode
		Printers []Printer
		Broken   bool
		Selected string
	}{codes, printers, err != nil, r.FormValue("printer")})
}

// adminLabel is the picture of one label, for printing from another computer.
func (a *App) adminLabel(w http.ResponseWriter, r *http.Request, u *User) error {
	codes, err := a.qrCodes(r.Context())
	if err != nil {
		return err
	}
	for _, c := range codes {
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
		return a.redirectBad(w, r, "/admin/qr", "Vyber tiskárnu.")
	}
	codes, err := a.qrCodes(r.Context())
	if err != nil {
		return err
	}
	var labels []*image.Paletted
	for _, c := range codes {
		if code == "all" || code == c.Path {
			img, err := drawLabel(c)
			if err != nil {
				return err
			}
			labels = append(labels, img)
		}
	}
	if len(labels) == 0 {
		return userError("Tento QR kód už neexistuje.")
	}
	if !a.printing.TryLock() {
		return a.redirectBad(w, r, page, "Právě se tiskne jiný štítek. Zkus to za chvíli.")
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
		return a.redirectBad(w, r, page, "Tisk na "+name+" se nepovedl. Tiskárna musí být zapnutá, blízko počítače, na kterém MlsKS běží, a spárovaná s ním.")
	}
	return a.redirect(w, r, page, "Odesláno na "+name+".")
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
	return template.HTML(fmt.Sprintf(`<svg viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="QR kód"><path fill="#fff" d="M0 0h%[1]dv%[1]dH0z"/><path d="%[3]s"/></svg>`,
		len(bitmap), len(bitmap), path.String())), nil
}
