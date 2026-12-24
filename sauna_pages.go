package main

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"
)

const shownSessions = 10

type visitRow struct {
	*Visit
	CanEdit bool
}

type sessionRow struct {
	*Session
	Rows  []visitRow
	Asked bool // the page already asks when the sauna was turned on
}

// canEdit: people correct their own visits and those they noted for others.
func canEdit(u *User, v *Visit) bool {
	return u.IsAdmin || v.UserID == u.ID || v.EnteredBy == u.ID
}

func (a *App) sauna(w http.ResponseWriter, r *http.Request, u *User) error {
	sessions, waiting, err := a.store.Sauna(r.Context())
	if err != nil {
		return err
	}
	price, err := a.store.Price(r.Context(), saunaPrice)
	if err != nil {
		return err
	}
	now := time.Now()
	d := struct {
		PerHour    Money
		Cap, Break string
		Mine       *Visit // the visit of the user who is inside
		Spent      string
		Inside     []*Visit
		Waiting    *Heat
		WaitingFor string
		Heating    *heating // when it is not hot enough yet
		WarmUntil  *time.Time
		Current    *sessionRow
		Older      []sessionRow
	}{PerHour: price, Cap: formatDuration(saunaCap), Break: formatDuration(saunaBreak),
		Waiting: waiting, Heating: stillHeating(sessions, waiting, now)}
	if waiting != nil {
		d.WaitingFor = formatDuration(now.Sub(waiting.Start))
	}
	for i, s := range slices.Backward(sessions) {
		row := sessionRow{Session: s}
		for _, v := range s.Visits {
			row.Rows = append(row.Rows, visitRow{v, canEdit(u, v)})
			if v.To == nil {
				d.Inside = append(d.Inside, v)
				if v.UserID == u.ID {
					d.Mine, d.Spent = v, formatDuration(v.end(now).Sub(v.From))
				}
			}
		}
		if i == len(sessions)-1 && waiting == nil && now.Sub(s.End) <= saunaBreak {
			row.Asked = s.Heat == nil
			d.Current = &row
			if len(d.Inside) == 0 {
				until := s.End.Add(saunaBreak)
				d.WarmUntil = &until
			}
			continue
		}
		if len(d.Older) == shownSessions {
			break
		}
		d.Older = append(d.Older, row)
	}
	return a.render(w, r, u, 200, "sauna", "Sauna", d)
}

// heating is about a sauna that is on, but not for long enough.
type heating struct {
	Since, Ready time.Time
}

func stillHeating(sessions []*Session, waiting *Heat, now time.Time) *heating {
	since, known, _ := heatingSince(sessions, waiting, now)
	ready := since.Add(minPreheat)
	if !known || !now.Before(ready) {
		return nil
	}
	return &heating{since, ready}
}

type enterData struct {
	Heating *heating // nil when the sauna is off, as far as we know
	Minimum string
}

// enterWarning returns nil when there is no reason to warn: the sauna is hot, or the user is already inside.
func (a *App) enterWarning(r *http.Request, u *User) (*enterData, error) {
	sessions, waiting, err := a.store.Sauna(r.Context())
	if err != nil {
		return nil, err
	}
	for _, s := range sessions {
		for _, v := range s.Visits {
			if v.UserID == u.ID && v.To == nil {
				return nil, nil
			}
		}
	}
	now := time.Now()
	h := stillHeating(sessions, waiting, now)
	if _, _, on := heatingSince(sessions, waiting, now); on && h == nil {
		return nil, nil
	}
	return &enterData{h, formatDuration(minPreheat)}, nil
}

// saunaEnterPage is the warning before entering a sauna that is not hot.
func (a *App) saunaEnterPage(w http.ResponseWriter, r *http.Request, u *User) error {
	d, err := a.enterWarning(r, u)
	if err != nil {
		return err
	}
	if d == nil {
		return a.redirect(w, r, "/sauna", "")
	}
	return a.render(w, r, u, 200, "sauna_enter", "Vstup do sauny", d)
}

func (a *App) saunaEnter(w http.ResponseWriter, r *http.Request, u *User) error {
	if r.PostFormValue("sure") != "yes" {
		if warning, err := a.enterWarning(r, u); err != nil {
			return err
		} else if warning != nil {
			return a.redirect(w, r, "/sauna/enter", "")
		}
	}
	price, err := a.store.Price(r.Context(), saunaPrice)
	if err != nil {
		return err
	}
	continued, err := a.store.EnterSauna(r.Context(), u.ID, price)
	if errors.Is(err, errInside) {
		return a.redirectBad(w, r, "/sauna", "V sauně už jsi.")
	}
	if err != nil {
		return err
	}
	if continued {
		return a.redirect(w, r, "/sauna", "Pokračuješ v předchozí návštěvě. Při odchodu naskenuj kód pro odchod.")
	}
	return a.redirect(w, r, "/sauna", "Užij si saunu. Při odchodu naskenuj kód pro odchod.")
}

func (a *App) saunaLeave(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := a.store.LeaveSauna(r.Context(), u.ID)
	if errors.Is(err, errNotFound) {
		return a.redirectBad(w, r, "/sauna", "V sauně teď nejsi. Pokud ti nesedí časy, uprav je níž u své návštěvy.")
	}
	if err != nil {
		return err
	}
	return a.redirect(w, r, txPath(id), "")
}

func (a *App) saunaTurnOn(w http.ResponseWriter, r *http.Request, u *User) error {
	if err := a.store.TurnOn(r.Context(), u.ID); err != nil {
		return a.problem(w, r, "/sauna", err)
	}
	return a.redirect(w, r, "/sauna", "Sauna se předehřívá. Připravená bude v "+time.Now().Add(minPreheat).Format("15:04")+".")
}

func (a *App) saunaSetHeat(w http.ResponseWriter, r *http.Request, u *User) error {
	start, err := formTime(r, "start", "Zapnuto")
	if err == nil && start == nil {
		err = userError("Vyplň, kdy se sauna zapnula.")
	}
	if err != nil {
		return a.problem(w, r, "/sauna", err)
	}
	heat, _ := strconv.ParseInt(r.PostFormValue("heat"), 10, 64)
	visit, _ := strconv.ParseInt(r.PostFormValue("visit"), 10, 64)
	if err := a.store.SetHeat(r.Context(), u.ID, heat, visit, *start); err != nil {
		return a.problem(w, r, "/sauna", err)
	}
	return a.redirect(w, r, "/sauna", "Čas zapnutí je uložený a ceny přepočítané.")
}

func (a *App) saunaCancelHeat(w http.ResponseWriter, r *http.Request, u *User) error {
	heat, _ := strconv.ParseInt(r.PostFormValue("heat"), 10, 64)
	if err := a.store.CancelHeat(r.Context(), heat); err != nil {
		return a.problem(w, r, "/sauna", err)
	}
	return a.redirect(w, r, "/sauna", "Zapnutí je zrušené.")
}

// ---- visits written by hand ----

type newVisitsData struct {
	From, To, Error, Cap string
	People               []splitPerson
}

func (a *App) saunaNew(w http.ResponseWriter, r *http.Request, u *User) error {
	users, err := a.store.Users(r.Context())
	if err != nil {
		return err
	}
	now := time.Now()
	d := newVisitsData{From: formatInput(now.Add(-time.Hour)), To: formatInput(now), Cap: formatDuration(saunaCap)}
	for _, p := range users {
		d.People = append(d.People, splitPerson{ID: p.ID, Name: p.Name, Me: p.ID == u.ID, Selected: p.ID == u.ID})
	}
	return a.render(w, r, u, 200, "sauna_new", "Zapsat návštěvu sauny", d)
}

func (a *App) saunaAdd(w http.ResponseWriter, r *http.Request, u *User) error {
	if err := r.ParseForm(); err != nil {
		return userError("Formulář se nepodařilo přečíst.")
	}
	users, err := a.store.Users(r.Context())
	if err != nil {
		return err
	}
	d := newVisitsData{From: r.PostForm.Get("from"), To: r.PostForm.Get("to"), Cap: formatDuration(saunaCap)}
	var ids []int64
	for _, p := range users {
		selected := slices.Contains(r.PostForm["person"], strconv.FormatInt(p.ID, 10))
		d.People = append(d.People, splitPerson{ID: p.ID, Name: p.Name, Me: p.ID == u.ID, Selected: selected})
		if selected {
			ids = append(ids, p.ID)
		}
	}
	err = a.addVisits(r, u, ids)
	var ue userError
	if errors.As(err, &ue) {
		d.Error = ue.Error()
		return a.render(w, r, u, http.StatusBadRequest, "sauna_new", "Zapsat návštěvu sauny", d)
	}
	if err != nil {
		return err
	}
	return a.redirect(w, r, "/sauna", "Zapsáno.")
}

func (a *App) addVisits(r *http.Request, u *User, ids []int64) error {
	from, to, err := formVisit(r)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return userError("Vyber aspoň jednoho člověka.")
	}
	price, err := a.store.Price(r.Context(), saunaPrice)
	if err != nil {
		return err
	}
	return a.store.AddVisits(r.Context(), u.ID, ids, from, to, price)
}

func formVisit(r *http.Request) (from time.Time, to *time.Time, err error) {
	start, err := formTime(r, "from", "Od")
	if err != nil {
		return from, nil, err
	}
	if start == nil {
		return from, nil, userError("Vyplň, kdy návštěva začala.")
	}
	to, err = formTime(r, "to", "Do")
	return *start, to, err
}

// editable loads the visit and the page to return to.
func (a *App) editable(r *http.Request, u *User) (*Visit, string, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, "", err
	}
	v, err := a.store.Visit(r.Context(), id)
	if err != nil {
		return nil, "", err
	}
	if !canEdit(u, v) {
		return nil, "", errNotFound
	}
	return v, "/sauna", nil
}

func (a *App) saunaVisit(w http.ResponseWriter, r *http.Request, u *User) error {
	v, _, err := a.editable(r, u)
	if err != nil {
		return err
	}
	return a.render(w, r, u, 200, "sauna_visit", "Upravit návštěvu sauny", struct {
		*Visit
		Mine bool
		Cap  string
	}{v, v.UserID == u.ID, formatDuration(saunaCap)})
}

func (a *App) saunaSave(w http.ResponseWriter, r *http.Request, u *User) error {
	v, back, err := a.editable(r, u)
	if err != nil {
		return err
	}
	from, to, err := formVisit(r)
	if err == nil {
		from = keepSeconds(v.From, from)
		if to != nil && v.To != nil {
			*to = keepSeconds(*v.To, *to)
		}
		err = a.store.SaveVisit(r.Context(), u.ID, v, from, to)
	}
	if err != nil {
		return a.problem(w, r, r.URL.Path, err)
	}
	return a.redirect(w, r, back, "Návštěva je upravená a ceny přepočítané.")
}

func (a *App) saunaRemove(w http.ResponseWriter, r *http.Request, u *User) error {
	v, back, err := a.editable(r, u)
	if err != nil {
		return err
	}
	if err := a.store.RemoveVisit(r.Context(), v.ID); err != nil {
		return err
	}
	return a.redirect(w, r, back, "Návštěva je odebraná a ceny přepočítané.")
}

// keepSeconds returns old when the form, which only has minutes, did not change it.
func keepSeconds(old, typed time.Time) time.Time {
	if formatInput(old) == formatInput(typed) {
		return old
	}
	return typed
}

func formatInput(t time.Time) string { return t.Local().Format("2006-01-02T15:04") }
