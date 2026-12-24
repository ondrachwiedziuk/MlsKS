package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Lunch is something to book. Like the items of Mlsník, lunches are in the database and
// lunches.json only fills an empty installation.
type Lunch struct {
	ID       string
	Name     string
	Cook     string
	Day      *time.Time // when it is served, at midnight UTC; nil when nobody filled it in
	Deadline time.Time  // for booking
}

// note describes the lunch in the transaction of a booking.
func (l Lunch) note() string {
	if l.Day == nil {
		return l.Name
	}
	return l.Name + " · " + formatDay(*l.Day)
}

var weekdays = [...]string{"neděle", "pondělí", "úterý", "středa", "čtvrtek", "pátek", "sobota"}

func formatDay(t time.Time) string { return weekdays[t.Weekday()] + " " + t.Format("2. 1. 2006") }

// checkDays refuses booking that would go on after the lunch was eaten.
func (l Lunch) checkDays() error {
	if l.Day != nil && l.Deadline.Local().Format(time.DateOnly) > l.Day.Format(time.DateOnly) {
		return errors.New("přihlášky nemůžou končit až po dni oběda")
	}
	return nil
}

func (l Lunch) Open() bool { return time.Now().Before(l.Deadline) }

// loadLunches reads lunches.json, which may be missing.
func loadLunches(dir string) ([]Lunch, error) {
	var entries []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Cook      string `json:"cook"`
		Date      string `json:"date"`
		BookUntil string `json:"book_until"`
	}
	if err := readJSON(filepath.Join(dir, "lunches.json"), &entries); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var lunches []Lunch
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Name == "" {
			return nil, errors.New("lunches.json: every lunch needs a name")
		}
		deadline, err := parseDeadline(e.BookUntil)
		if err != nil {
			return nil, fmt.Errorf("lunches.json: %s: %w", e.Name, err)
		}
		var day *time.Time
		if e.Date != "" {
			t, err := time.Parse(time.DateOnly, e.Date)
			if err != nil {
				return nil, fmt.Errorf(`lunches.json: %s: date %q must look like "2027-01-12"`, e.Name, e.Date)
			}
			day = &t
		}
		// Bookings from the time when the file was in use refer to this id.
		if e.ID == "" {
			e.ID = e.Name + " " + e.BookUntil
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("lunches.json: %q is there twice", e.ID)
		}
		seen[e.ID] = true
		lunches = append(lunches, Lunch{e.ID, e.Name, e.Cook, day, deadline})
	}
	return lunches, nil
}

// parseDeadline accepts a date with time, or a date alone, which lasts until the end of that day.
func parseDeadline(s string) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local); err == nil {
		return t, nil
	}
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		return t, fmt.Errorf(`book_until %q must look like "2027-01-11" or "2027-01-11 18:00"`, s)
	}
	return t.AddDate(0, 0, 1).Add(-time.Second), nil // shown as 23:59
}

// ImportLunches takes over the lunches from lunches.json.
func (s *Store) ImportLunches(ctx context.Context, dir string) error {
	return s.importOnce(ctx, "lunches", func(tx pgx.Tx) error {
		lunches, err := loadLunches(dir)
		if err != nil {
			return err
		}
		for _, l := range lunches {
			if err := insertLunch(ctx, tx, l); err != nil {
				return err
			}
		}
		log.Printf("took over %d lunches from lunches.json, from now on they are edited in the app", len(lunches))
		return nil
	})
}

// ImportLunchPrice takes over the price from prices.json, unless there already is one.
func (s *Store) ImportLunchPrice(ctx context.Context, price Money) error {
	if price > 0 {
		_, err := s.db.Exec(ctx, `INSERT INTO prices (name, price) VALUES ('lunch', $1) ON CONFLICT DO NOTHING`, price)
		return err
	}
	if _, err := s.LunchPrice(ctx); errors.Is(err, errNotFound) {
		return errors.New("prices.json: lunch must be set for the first start")
	} else if err != nil {
		return err
	}
	return nil
}

// LunchPrice is the same for all lunches.
func (s *Store) LunchPrice(ctx context.Context) (price Money, err error) {
	err = s.db.QueryRow(ctx, `SELECT price FROM prices WHERE name = 'lunch'`).Scan(&price)
	return
}

func (s *Store) SetLunchPrice(ctx context.Context, price Money) error {
	_, err := s.db.Exec(ctx, `UPDATE prices SET price = $1 WHERE name = 'lunch'`, price)
	return err
}

func insertLunch(ctx context.Context, tx pgx.Tx, l Lunch) error {
	_, err := tx.Exec(ctx, `INSERT INTO lunches (id, name, cook, day, book_until) VALUES ($1, $2, $3, $4, $5)`, l.ID, l.Name, l.Cook, l.Day, l.Deadline)
	return err
}

// Lunches lists the open ones first, then the closed ones, both starting with the day nearest to today.
func (s *Store) Lunches(ctx context.Context) ([]Lunch, error) {
	rows, _ := s.db.Query(ctx, `SELECT id, name, cook, day, book_until FROM lunches
		ORDER BY book_until <= now(), abs(coalesce(day, book_until::date) - $1::date), book_until, name, id`, time.Now().Format(time.DateOnly))
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Lunch])
}

func (s *Store) Lunch(ctx context.Context, id string) (Lunch, error) {
	rows, _ := s.db.Query(ctx, `SELECT id, name, cook, day, book_until FROM lunches WHERE id = $1`, id)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Lunch])
}

// changeLunches runs change and refuses the result if one lunch is there twice.
func (s *Store) changeLunches(ctx context.Context, change func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE lunches IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if err := change(tx); err != nil {
			return err
		}
		var name string
		err := tx.QueryRow(ctx, `SELECT min(name) FROM lunches GROUP BY lower(name), day, date_trunc('minute', book_until) HAVING count(*) > 1 LIMIT 1`).Scan(&name)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return userError("Oběd „" + name + "“ by tam byl na stejný den dvakrát.")
	})
}

func (s *Store) AddLunch(ctx context.Context, l Lunch) error {
	return s.changeLunches(ctx, func(tx pgx.Tx) error { return insertLunch(ctx, tx, l) })
}

// SaveLunches changes and removes lunches together with their bookings.
func (s *Store) SaveLunches(ctx context.Context, changed []Lunch, removed []string) error {
	return s.changeLunches(ctx, func(tx pgx.Tx) error {
		ids := append([]string{}, removed...)
		for _, l := range changed {
			ids = append(ids, l.ID)
		}
		// First the bookings, then their users, like everywhere else; see SaveTransaction.
		rows, _ := tx.Query(ctx, `SELECT user_id FROM transactions WHERE kind = 'lunch_booking' AND ref = ANY($1) ORDER BY id FOR UPDATE`, ids)
		users, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if _, err := lockUsers(ctx, tx, users); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM transactions WHERE kind = 'lunch_booking' AND ref = ANY($1)`, removed); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM lunches WHERE id = ANY($1)`, removed); err != nil {
			return err
		}
		for _, l := range changed {
			if _, err := tx.Exec(ctx, `UPDATE lunches SET name = $2, cook = $3, day = $4, book_until = $5 WHERE id = $1`, l.ID, l.Name, l.Cook, l.Day, l.Deadline); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE transactions SET description = $2 WHERE kind = 'lunch_booking' AND ref = $1 AND description <> $2`, l.ID, l.note()); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- admin page ----

// lunchForm is a lunch as typed in the form.
type lunchForm struct {
	ID, Name, Cook, Day, Until string
	Remove                     bool
	Booked                     int
	Closed                     bool
}

type adminLunchesData struct {
	Rows            []lunchForm
	New             lunchForm
	Error, NewError string
	Price           Money
}

func (f lunchForm) parse() (Lunch, error) {
	l := Lunch{ID: f.ID, Name: strings.Join(strings.Fields(f.Name), " "), Cook: strings.Join(strings.Fields(f.Cook), " ")}
	if l.Name == "" {
		return l, userError("Každý oběd musí mít název.")
	}
	if len([]rune(l.Name)) > 200 || len([]rune(l.Cook)) > 200 {
		return l, userError("Název nebo jméno kuchaře je moc dlouhé.")
	}
	var err error
	if l.Deadline, err = time.ParseInLocation("2006-01-02T15:04", f.Until, time.Local); err != nil {
		return l, userError(l.Name + ": vyplň, do kdy se dá přihlásit.")
	}
	if f.Day != "" {
		day, err := time.Parse(time.DateOnly, f.Day)
		if err != nil {
			return l, userError(l.Name + ": datum oběda není platné.")
		}
		l.Day = &day
	}
	if err := l.checkDays(); err != nil {
		return l, userError(l.Name + ": " + err.Error() + ".")
	}
	return l, nil
}

func (a *App) adminLunches(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.showLunches(w, r, u, adminLunchesData{})
}

// showLunches renders the page. What was typed stays in the rows; d.Rows is nil when nothing was.
func (a *App) showLunches(w http.ResponseWriter, r *http.Request, u *User, d adminLunchesData) error {
	lunches, err := a.store.Lunches(r.Context())
	if err != nil {
		return err
	}
	bookings, err := a.store.Bookings(r.Context())
	if err != nil {
		return err
	}
	if d.Price, err = a.store.LunchPrice(r.Context()); err != nil {
		return err
	}
	typed := map[string]lunchForm{}
	for _, f := range d.Rows {
		typed[f.ID] = f
	}
	d.Rows = nil
	for _, l := range lunches {
		f, ok := typed[l.ID]
		if !ok {
			f = lunchForm{ID: l.ID, Name: l.Name, Cook: l.Cook, Until: formatInput(l.Deadline)}
			if l.Day != nil {
				f.Day = l.Day.Format(time.DateOnly)
			}
		}
		f.Booked, f.Closed = len(bookings[l.ID]), !l.Open()
		d.Rows = append(d.Rows, f)
	}
	status := http.StatusOK
	if d.Error != "" || d.NewError != "" {
		status = http.StatusBadRequest
	}
	return a.render(w, r, u, status, "admin_lunches", "Úprava obědů", d)
}

func (a *App) adminLunchPrice(w http.ResponseWriter, r *http.Request, u *User) error {
	price, err := ParseMoney(strings.TrimSpace(r.PostFormValue("price")))
	if err != nil {
		return a.redirectBad(w, r, "/admin/lunches", "Cena oběda: "+err.Error()+".")
	}
	if price == 0 {
		return a.redirectBad(w, r, "/admin/lunches", "Cena oběda musí být vyšší než nula.")
	}
	old, err := a.store.LunchPrice(r.Context())
	if err != nil {
		return err
	}
	if price == old {
		return a.redirect(w, r, "/admin/lunches", "Nic se nezměnilo.")
	}
	if err := a.store.SetLunchPrice(r.Context(), price); err != nil {
		return err
	}
	log.Printf("admin %d changed the price of lunch from %s to %s", u.ID, old, price)
	return a.redirect(w, r, "/admin/lunches", "Cena oběda je změněná. Na vytištěném QR kódu zůstala stará, proto ho vytiskni znovu.")
}

func (a *App) adminAddLunch(w http.ResponseWriter, r *http.Request, u *User) error {
	d := adminLunchesData{New: lunchForm{ID: rand.Text(), Name: r.PostFormValue("name"), Cook: r.PostFormValue("cook"),
		Day: r.PostFormValue("day"), Until: r.PostFormValue("until")}}
	l, err := d.New.parse()
	if err == nil && l.Day == nil {
		err = userError("Vyplň datum oběda.")
	}
	if err == nil && !l.Open() {
		err = userError("Termín přihlášek už uplynul.")
	}
	if err == nil {
		err = a.store.AddLunch(r.Context(), l)
	}
	var ue userError
	if errors.As(err, &ue) {
		d.NewError = ue.Error()
		return a.showLunches(w, r, u, d)
	}
	if err != nil {
		return err
	}
	log.Printf("admin %d added lunch %s", u.ID, l.Name)
	return a.redirect(w, r, "/admin/lunches", "Přidáno: "+l.Name+".")
}

func (a *App) adminSaveLunches(w http.ResponseWriter, r *http.Request, u *User) error {
	if err := r.ParseForm(); err != nil {
		return userError("Formulář se nepodařilo přečíst.")
	}
	lunches, err := a.store.Lunches(r.Context())
	if err != nil {
		return err
	}
	var d adminLunchesData
	var changed []Lunch
	var removed, notes []string
	for _, old := range lunches {
		if !r.PostForm.Has("name_" + old.ID) {
			continue // another admin added it after this page was opened
		}
		f := lunchForm{ID: old.ID, Name: r.PostForm.Get("name_" + old.ID), Cook: r.PostForm.Get("cook_" + old.ID),
			Day: r.PostForm.Get("day_" + old.ID), Until: r.PostForm.Get("until_" + old.ID), Remove: r.PostForm.Get("remove_"+old.ID) == "yes"}
		d.Rows = append(d.Rows, f)
		if f.Remove {
			removed = append(removed, old.ID)
			notes = append(notes, "removed "+old.Name)
			continue
		}
		l, err := f.parse()
		if err == nil && l.Day == nil && old.Day != nil {
			err = userError(l.Name + ": vyplň datum oběda.")
		}
		if err != nil {
			if d.Error == "" {
				d.Error = err.Error()
			}
			continue
		}
		l.Deadline = keepSeconds(old.Deadline, l.Deadline)
		if l.note() != old.note() || l.Cook != old.Cook || !l.Deadline.Equal(old.Deadline) {
			changed = append(changed, l)
			notes = append(notes, fmt.Sprintf("%s until %s -> %s until %s", old.note(), formatInput(old.Deadline), l.note(), formatInput(l.Deadline)))
		}
	}
	if d.Error != "" {
		return a.showLunches(w, r, u, d)
	}
	if len(notes) == 0 {
		return a.redirect(w, r, "/admin/lunches", "Nic se nezměnilo.")
	}
	err = a.store.SaveLunches(r.Context(), changed, removed)
	var ue userError
	if errors.As(err, &ue) {
		d.Error = ue.Error()
		return a.showLunches(w, r, u, d)
	}
	if err != nil {
		return err
	}
	log.Printf("admin %d changed lunches: %s", u.ID, strings.Join(notes, ", "))
	return a.redirect(w, r, "/admin/lunches", "Uloženo.")
}
