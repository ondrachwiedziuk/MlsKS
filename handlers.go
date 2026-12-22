package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const pageSize = 50

// ---- overview ----

func (a *App) home(w http.ResponseWriter, r *http.Request, u *User) error {
	inside, err := a.store.OpenSauna(r.Context(), u.ID)
	if err != nil {
		return err
	}
	txs, err := a.store.Transactions(r.Context(), u.ID, 0, 8)
	if err != nil {
		return err
	}
	return a.render(w, r, u, 200, "home", "Home", struct {
		Sauna *time.Time
		Txs   []Transaction
	}{inside, txs})
}

type historyData struct {
	Txs   []Transaction
	Older int64 // id to continue from, 0 at the end
}

func (a *App) loadHistory(r *http.Request, userID int64) (historyData, error) {
	before, _ := strconv.ParseInt(r.FormValue("before"), 10, 64)
	txs, err := a.store.Transactions(r.Context(), userID, before, pageSize+1)
	d := historyData{Txs: txs}
	if len(txs) > pageSize {
		d.Txs = txs[:pageSize]
		d.Older = d.Txs[pageSize-1].ID
	}
	return d, err
}

func (a *App) history(w http.ResponseWriter, r *http.Request, u *User) error {
	d, err := a.loadHistory(r, u.ID)
	if err != nil {
		return err
	}
	return a.render(w, r, u, 200, "history", "History", d)
}

func (a *App) receipt(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	t, err := a.store.Transaction(r.Context(), u.ID, id)
	if err != nil {
		return err
	}
	return a.render(w, r, u, 200, "receipt", t.Name, t)
}

func (a *App) undo(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	err = a.store.Undo(r.Context(), u.ID, id)
	if errors.Is(err, errNotFound) {
		return userError("This can no longer be undone. Ask an admin to correct it.")
	}
	if err != nil {
		return err
	}
	return a.redirect(w, r, "/", "Undone.")
}

// ---- mlsník and bezinka ----

func (a *App) mlsnik(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.render(w, r, u, 200, "mlsnik", "Mlsník", a.catalog.Get())
}

type buyData struct {
	Kind  string
	Item  Item
	After Money
}

func (a *App) buyPage(w http.ResponseWriter, r *http.Request, u *User) error {
	kind := r.PathValue("kind")
	item, ok := a.catalog.Get().Item(kind, r.FormValue("item"))
	if !ok {
		return errNotFound
	}
	return a.render(w, r, u, 200, "buy", item.Name, buyData{kind, item, u.Balance - item.Price})
}

func (a *App) buy(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.purchase(w, r, u, r.PathValue("kind"), r.PostFormValue("item"))
}

func (a *App) purchase(w http.ResponseWriter, r *http.Request, u *User, kind, code string) error {
	item, ok := a.catalog.Get().Item(kind, code)
	if !ok {
		return userError("This is not on sale any more.")
	}
	id, err := a.store.AddTransaction(r.Context(), Transaction{UserID: u.ID, Kind: kind, Name: item.Name, Amount: -item.Price})
	if err != nil {
		return err
	}
	return a.redirect(w, r, txPath(id), "")
}

// ---- QR codes ----

// scan guards the addresses behind the QR codes, which act as soon as they are opened.
// Browsers must not trigger them by preloading. Following a link on another website
// only shows the page of the app where the same thing can be done by hand.
func (a *App) scan(h handler) handler {
	return func(w http.ResponseWriter, r *http.Request, u *User) error {
		if r.Method != http.MethodGet || strings.Contains(r.Header.Get("Sec-Purpose")+r.Header.Get("Purpose"), "prefetch") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return nil
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
			to := "/" // arrival and departure
			switch code := r.PathValue("code"); {
			case code != "":
				to = "/buy/bezinka?item=" + url.QueryEscape(code)
			case r.URL.Path == "/qr/lunch":
				to = "/lunch"
			case strings.HasPrefix(r.URL.Path, "/qr/sauna/"):
				to = "/sauna"
			}
			return a.redirect(w, r, to, "")
		}
		return h(w, r, u)
	}
}

func (a *App) scanBezinka(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.purchase(w, r, u, "bezinka", r.PathValue("code"))
}

func (a *App) scanLunch(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.purchase(w, r, u, "lunch", "")
}

// ---- arrival and departure ----

func (a *App) arrive(w http.ResponseWriter, r *http.Request, u *User) error {
	changed, err := a.store.Arrive(r.Context(), u.ID)
	if err != nil {
		return err
	}
	if !changed {
		return a.redirectBad(w, r, "/", "Your arrival is already noted. If the time is wrong, correct it in Account.")
	}
	return a.redirect(w, r, "/", "Welcome! Your arrival is noted.")
}

func (a *App) depart(w http.ResponseWriter, r *http.Request, u *User) error {
	changed, err := a.store.Depart(r.Context(), u.ID)
	if err != nil {
		return err
	}
	if !changed {
		return a.redirectBad(w, r, "/", "You are not marked as here, so your departure was not noted. You can fill in both times in Account.")
	}
	return a.redirect(w, r, "/", "Goodbye! Your departure is noted.")
}

// ---- sauna ----

func (a *App) sauna(w http.ResponseWriter, r *http.Request, u *User) error {
	inside, err := a.store.OpenSauna(r.Context(), u.ID)
	if err != nil {
		return err
	}
	perHour := a.catalog.Get().SaunaPerHour
	d := struct {
		Since   *time.Time
		PerHour Money
		Spent   string
		SoFar   Money
		Cap     string
	}{Since: inside, PerHour: perHour, Cap: formatDuration(saunaCap)}
	if inside != nil {
		spent := time.Since(*inside)
		d.Spent, d.SoFar = formatDuration(spent), saunaPrice(perHour, spent)
	}
	return a.render(w, r, u, 200, "sauna", "Sauna", d)
}

func (a *App) saunaEnter(w http.ResponseWriter, r *http.Request, u *User) error {
	entered, err := a.store.EnterSauna(r.Context(), u.ID)
	if err != nil {
		return err
	}
	if !entered {
		return a.redirectBad(w, r, "/sauna", "You were already inside. If you forgot to scan the exit last time, leave now. You pay for "+formatDuration(saunaCap)+" at most.")
	}
	return a.redirect(w, r, "/sauna", "Enjoy the sauna. Scan the exit code when you leave.")
}

func (a *App) saunaLeave(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := a.store.LeaveSauna(r.Context(), u.ID, a.catalog.Get().SaunaPerHour)
	if errors.Is(err, errNotFound) {
		return a.redirectBad(w, r, "/sauna", "You are not in the sauna, so there is nothing to pay.")
	}
	if err != nil {
		return err
	}
	return a.redirect(w, r, txPath(id), "")
}

// ---- lunch ----

type lunchRow struct {
	Lunch
	Mine   bool
	Booked []Booking
}

func (a *App) lunch(w http.ResponseWriter, r *http.Request, u *User) error {
	bookings, err := a.store.Bookings(r.Context())
	if err != nil {
		return err
	}
	c := a.catalog.Get()
	var open, closed []lunchRow
	for _, l := range c.Lunches {
		row := lunchRow{Lunch: l, Booked: bookings[l.ID]}
		row.Mine = slices.ContainsFunc(row.Booked, func(b Booking) bool { return b.UserID == u.ID })
		if l.Open() {
			open = append(open, row)
		} else {
			closed = append(closed, row)
		}
	}
	slices.SortStableFunc(open, func(a, b lunchRow) int { return a.Deadline.Compare(b.Deadline) })
	slices.SortStableFunc(closed, func(a, b lunchRow) int { return b.Deadline.Compare(a.Deadline) })
	return a.render(w, r, u, 200, "lunch", "Lunch", struct {
		Price        Money
		Open, Closed []lunchRow
	}{c.LunchPrice, open, closed})
}

func (a *App) openLunch(r *http.Request) (Lunch, error) {
	l, ok := a.catalog.Get().Lunch(r.PostFormValue("id"))
	if !ok {
		return l, userError("This lunch is no longer on the list.")
	}
	if !l.Open() {
		return l, userError("Booking of this lunch is already closed.")
	}
	return l, nil
}

func (a *App) lunchBook(w http.ResponseWriter, r *http.Request, u *User) error {
	l, err := a.openLunch(r)
	if err != nil {
		return err
	}
	if err := a.store.BookLunch(r.Context(), u.ID, l); err != nil {
		return err
	}
	return a.redirect(w, r, "/lunch", "Booked: "+l.Name+".")
}

func (a *App) lunchCancel(w http.ResponseWriter, r *http.Request, u *User) error {
	l, err := a.openLunch(r)
	if err != nil {
		return err
	}
	if err := a.store.CancelLunch(r.Context(), u.ID, l); err != nil {
		return err
	}
	return a.redirect(w, r, "/lunch", "Booking cancelled: "+l.Name+".")
}

// ---- shared expenses ----

type splitPerson struct {
	ID       int64
	Name     string
	Me       bool
	Selected bool
	Share    string // as typed
}

type splitData struct {
	Ref, Amount, Name, Description string
	Error                          string
	People                         []splitPerson
}

func (a *App) splitPage(w http.ResponseWriter, r *http.Request, u *User) error {
	users, err := a.store.Users(r.Context())
	if err != nil {
		return err
	}
	d := splitData{Ref: rand.Text()}
	for _, p := range users {
		me := p.ID == u.ID
		d.People = append(d.People, splitPerson{ID: p.ID, Name: p.Name, Me: me, Selected: me})
	}
	return a.render(w, r, u, 200, "split", "Split a payment", d)
}

// split handles both steps, choosing people and dividing the amount. The action is
// "people" (back to step one), "equal" (step two with equal shares) or "save".
// Everything typed so far travels in the form.
func (a *App) split(w http.ResponseWriter, r *http.Request, u *User) error {
	if err := r.ParseForm(); err != nil {
		return userError("The form could not be read.")
	}
	users, err := a.store.Users(r.Context())
	if err != nil {
		return err
	}
	d := splitData{Ref: r.PostForm.Get("ref"), Amount: strings.TrimSpace(r.PostForm.Get("amount")),
		Name: r.PostForm.Get("name"), Description: r.PostForm.Get("description")}
	if d.Ref == "" || len(d.Ref) > 64 {
		return userError("The form is incomplete. Please start again.")
	}
	var selected []*splitPerson
	for _, p := range users {
		id := strconv.FormatInt(p.ID, 10)
		d.People = append(d.People, splitPerson{ID: p.ID, Name: p.Name, Me: p.ID == u.ID,
			Selected: slices.Contains(r.PostForm["person"], id), Share: strings.TrimSpace(r.PostForm.Get("share_" + id))})
	}
	for i := range d.People {
		if d.People[i].Selected {
			selected = append(selected, &d.People[i])
		}
	}

	show := func(page, problem string) error {
		d.Error = problem
		status := http.StatusOK
		if problem != "" {
			status = http.StatusBadRequest
		}
		return a.render(w, r, u, status, page, "Split a payment", d)
	}

	action := r.PostForm.Get("action")
	if action == "people" {
		return show("split", "")
	}
	total, err := ParseMoney(d.Amount)
	if err != nil {
		return show("split", "How much did you pay? "+capitalize(err.Error())+".")
	}
	if total == 0 {
		return show("split", "How much did you pay?")
	}
	name, err := formText(r, "name", "What it was for", true)
	if err != nil {
		return show("split", err.Error())
	}
	description, err := formText(r, "description", "The note", false)
	if err != nil {
		return show("split", err.Error())
	}
	if len(selected) == 0 || (len(selected) == 1 && selected[0].Me) {
		return show("split", "Select at least one other person.")
	}

	if action != "save" {
		for i, share := range splitEqually(total, len(selected)) {
			selected[i].Share = share.String()
		}
		return show("split2", "")
	}

	var sum Money
	var shares []Share
	for _, p := range selected {
		if p.Share == "" {
			continue
		}
		m, err := ParseMoney(p.Share)
		if err != nil {
			return show("split2", p.Name+": "+err.Error()+".")
		}
		sum += m
		if m > 0 {
			shares = append(shares, Share{p.ID, m})
		}
	}
	currency := a.catalog.Get().Currency
	switch {
	case sum < total:
		return show("split2", fmt.Sprintf("%s %s of %s %s is not assigned to anyone yet.", total-sum, currency, total, currency))
	case sum > total:
		return show("split2", fmt.Sprintf("The shares are %s %s more than the %s %s you paid.", sum-total, currency, total, currency))
	}

	// The payer's id in the reference keeps people from touching each other's expenses.
	ref := fmt.Sprintf("%d-%s", u.ID, d.Ref)
	id, err := a.store.AddShared(r.Context(), u, ref, name, description, shares)
	if errors.Is(err, errDuplicate) {
		return a.redirect(w, r, "/", "This payment was already saved.")
	}
	if errors.Is(err, errGone) {
		return show("split", capitalize(err.Error())+".")
	}
	if err != nil {
		return err
	}
	return a.redirect(w, r, txPath(id), "")
}

func capitalize(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// ---- own account ----

func (a *App) account(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.render(w, r, u, 200, "account", "Account", u)
}

// readInfo copies the fields people may edit about themselves from the form to u.
func readInfo(r *http.Request, u *User) (err error) {
	if u.Name, err = formText(r, "name", "The name", true); err != nil {
		return
	}
	if u.Email, err = formEmail(r); err != nil {
		return
	}
	if u.Arrival, err = formTime(r, "arrival", "The arrival"); err != nil {
		return
	}
	if u.Departure, err = formTime(r, "departure", "The departure"); err != nil {
		return
	}
	for _, t := range []*time.Time{u.Arrival, u.Departure} {
		if t != nil && t.After(time.Now()) {
			return userError("The arrival and the departure cannot be in the future.")
		}
	}
	if u.Departure != nil && u.Arrival == nil {
		return userError("Fill in the arrival too.")
	}
	if u.Arrival != nil && u.Departure != nil && u.Departure.Before(*u.Arrival) {
		return userError("The departure is before the arrival.")
	}
	return nil
}

func formEmail(r *http.Request) (string, error) {
	s := strings.TrimSpace(r.FormValue("email"))
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s || len(s) > 200 {
		return "", userError("The email address is not valid.")
	}
	return s, nil
}

func (a *App) saveInfo(r *http.Request, u *User) error {
	err := a.store.UpdateUser(r.Context(), u)
	if errors.Is(err, errEmailUsed) || errors.Is(err, errLastAdmin) {
		return userError(capitalize(err.Error()) + ".")
	}
	return err
}

func (a *App) accountSave(w http.ResponseWriter, r *http.Request, u *User) error {
	edited := *u
	if err := readInfo(r, &edited); err != nil {
		return a.problem(w, r, "/account", err)
	}
	if err := a.saveInfo(r, &edited); err != nil {
		return a.problem(w, r, "/account", err)
	}
	return a.redirect(w, r, "/account", "Saved.")
}

// problem goes back to a form with a message when the user can fix the error.
func (a *App) problem(w http.ResponseWriter, r *http.Request, to string, err error) error {
	var ue userError
	if errors.As(err, &ue) {
		return a.redirectBad(w, r, to, ue.Error())
	}
	return err
}

func (a *App) accountPassword(w http.ResponseWriter, r *http.Request, u *User) error {
	if !u.CheckPassword(r.PostFormValue("current")) {
		return a.redirectBad(w, r, "/account", "The current password is wrong.")
	}
	password := r.PostFormValue("password")
	if err := checkPassword(password); err != nil {
		return a.problem(w, r, "/account", err)
	}
	if password != r.PostFormValue("again") {
		return a.redirectBad(w, r, "/account", "The new passwords do not match.")
	}
	if err := a.store.SetPassword(r.Context(), u.ID, password); err != nil {
		return err
	}
	if err := a.startSession(w, r, u.ID); err != nil {
		return err
	}
	return a.redirect(w, r, "/account", "Password changed. Other devices were logged out.")
}

func (a *App) accountTheme(w http.ResponseWriter, r *http.Request, u *User) error {
	switch t := r.PostFormValue("theme"); t {
	case "light", "dark":
		a.setCookie(w, themeCookie, t, 365*24*60*60)
	default:
		a.setCookie(w, themeCookie, "", -1)
	}
	return a.redirect(w, r, "/account", "")
}

func (a *App) accountRemove(w http.ResponseWriter, r *http.Request, u *User) error {
	if u.Balance != 0 {
		return a.redirectBad(w, r, "/account", "Settle your balance with an admin before you remove the account.")
	}
	if !u.CheckPassword(r.PostFormValue("current")) {
		return a.redirectBad(w, r, "/account", "The current password is wrong.")
	}
	if err := a.store.RemoveUser(r.Context(), u.ID); errors.Is(err, errLastAdmin) {
		return a.redirectBad(w, r, "/account", capitalize(err.Error())+".")
	} else if err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, "", -1)
	return a.redirect(w, r, "/login", "Your account was removed.")
}
