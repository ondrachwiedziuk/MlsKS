package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// at makes a time from minutes after noon.
func at(minutes int) time.Time {
	return time.Date(2027, 1, 11, 12, minutes, 0, 0, time.UTC)
}

func visit(user int64, from, to int) *Visit {
	end := at(to)
	return &Visit{ID: int64(from)*1000 + user, UserID: user, From: at(from), To: &end, PerHour: 10000, Assumed: 30, MaxBreak: 30}
}

func prices(s *Session) (p []Money) {
	for _, v := range s.Visits {
		p = append(p, v.Price)
	}
	return
}

func TestSaunaExample(t *testing.T) {
	// Turned on at 17:20, Anna 18-20, Petr 18-19, Eva 18:30-19.
	visits := []*Visit{visit(1, 360, 480), visit(2, 360, 420), visit(3, 390, 420)}
	sessions, waiting := saunaSessions(visits, []*Heat{{ID: 1, Start: at(320)}}, at(1000))
	if len(sessions) != 1 || waiting != nil {
		t.Fatal(sessions, waiting)
	}
	s := sessions[0]
	if got := prices(s); !slices.Equal(got, []Money{16389, 6389, 3889}) || s.Total != 26667 || visits[0].Preheat != 2222 {
		t.Error(got, s.Total, visits[0].Preheat)
	}
}

func TestSaunaSessions(t *testing.T) {
	heat := func(id int64, start int) *Heat { return &Heat{ID: id, Start: at(start)} }
	open := visit(1, 0, 0)
	open.To = nil
	for name, c := range map[string]struct {
		visits  []*Visit
		heats   []*Heat
		now     int
		starts  []int
		totals  []Money
		waiting int64
	}{
		"nobody noted turning it on":         {[]*Visit{visit(1, 60, 120)}, nil, 999, []int{30}, []Money{15000}, 0},
		"a short break continues":            {[]*Visit{visit(1, 0, 30), visit(1, 60, 90)}, nil, 999, []int{-30}, []Money{20000}, 0},
		"a long break heats again":           {[]*Visit{visit(1, 0, 30), visit(1, 61, 91)}, nil, 999, []int{-30, 31}, []Money{10000, 10000}, 0},
		"turned on again after a short stop": {[]*Visit{visit(1, 0, 30), visit(1, 60, 90)}, []*Heat{heat(7, 48)}, 999, []int{-30, 48}, []Money{10000, 7000}, 0},
		"turned on while people are inside":  {[]*Visit{visit(1, 0, 60), visit(2, 30, 60)}, []*Heat{heat(7, 20)}, 999, []int{-30}, []Money{15000}, 0},
		"nobody came for hours":              {[]*Visit{visit(1, 300, 360)}, []*Heat{heat(7, 0)}, 999, []int{270}, []Money{15000}, 0},
		"heating up":                         {[]*Visit{visit(1, 0, 60)}, []*Heat{heat(7, 100)}, 110, []int{-30}, []Money{15000}, 7},
		"heating up is forgotten":            {nil, []*Heat{heat(7, 0)}, 121, nil, nil, 0},
		"still inside":                       {[]*Visit{open}, nil, 60, []int{-30}, []Money{15000}, 0},
		"forgot to leave":                    {[]*Visit{open}, nil, 999, []int{-30}, []Money{35000}, 0},
	} {
		sessions, waiting := saunaSessions(c.visits, c.heats, at(c.now))
		var starts []int
		var totals []Money
		for _, s := range sessions {
			starts = append(starts, int(s.Start.Sub(at(0)).Minutes()))
			totals = append(totals, s.Total)
		}
		var w int64
		if waiting != nil {
			w = waiting.ID
		}
		if !slices.Equal(starts, c.starts) || !slices.Equal(totals, c.totals) || w != c.waiting {
			t.Errorf("%s: starts %v, totals %v, waiting %d", name, starts, totals, w)
		}
	}
	// going out to cool down does not cost another share of the preheating
	sessions, _ := saunaSessions([]*Visit{visit(1, 0, 60), visit(2, 0, 30), visit(2, 45, 60)}, nil, at(999))
	if got := prices(sessions[0]); !slices.Equal(got, []Money{2500 + 2500 + 1250 + 2500, 2500 + 2500, 1250}) {
		t.Error(got)
	}
}

func TestSaunaAddsUp(t *testing.T) {
	for range 3000 {
		var visits []*Visit
		for i := range 1 + rand.IntN(8) {
			from := rand.IntN(300)
			v := visit(int64(i%5), from, from+rand.IntN(121))
			v.PerHour = 9973
			visits = append(visits, v)
		}
		slices.SortFunc(visits, func(a, b *Visit) int { return a.From.Compare(b.From) })
		sessions, _ := saunaSessions(visits, []*Heat{{ID: 1, Start: at(rand.IntN(300))}}, at(999))
		n := 0
		for i, s := range sessions {
			var sum Money
			for _, v := range s.Visits {
				n++
				sum += v.Price
				if v.Price < 0 {
					t.Fatal("negative price", v.Price)
				}
			}
			if sum != s.Total {
				t.Fatalf("prices add up to %s, the heating cost %s", sum, s.Total)
			}
			if i > 0 && s.Start.Before(sessions[i-1].End) {
				t.Fatal("two heatings overlap")
			}
		}
		if n != len(visits) {
			t.Fatal("lost a visit")
		}
	}
}

// ---- with the database ----

// ago moves everything in the sauna into the past.
func (e *env) ago(d time.Duration) {
	e.t.Helper()
	_, err := e.store.db.Exec(context.Background(), `WITH v AS (UPDATE sauna_visits SET came = came - $1::interval, gone = gone - $1::interval)
		UPDATE sauna_heats SET turned_on = turned_on - $1::interval`, d)
	if err != nil {
		e.t.Fatal(err)
	}
}

// about allows for the seconds that pass during a test.
func (e *env) about(id int64, want Money) {
	e.t.Helper()
	u, err := e.store.User(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	if diff := u.Balance - want; diff < -60 || diff > 60 {
		e.t.Errorf("user %d: balance %s, want about %s", id, u.Balance, want)
	}
	e.balance(id, u.Balance)
}

func TestSaunaScanning(t *testing.T) {
	e := newEnv(t) // 60 Kč per hour
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	p, v := e.loggedIn("Petr"), e.loggedIn("Eva")
	contains := func(page, text string) {
		t.Helper()
		if !strings.Contains(page, text) {
			t.Errorf("no %q in %s", text, page)
		}
	}
	path, _, page := p.get("/qr/sauna/leave")
	if path != "/sauna" {
		t.Error(path)
	}
	contains(page, "V sauně teď nejsi")
	contains(page, "Sauna je vypnutá")

	_, _, page = p.get("/qr/sauna/heat")
	contains(page, "Sauna se předehřívá")
	_, _, page = v.get("/qr/sauna/heat")
	contains(page, "Sauna už se předehřívá")
	e.ago(40 * time.Minute)
	// 40 minutes are not enough, so entering needs a confirmation
	for range 2 {
		path, _, page = p.get("/qr/sauna/enter")
		contains(page, "Sauna ještě není připravená")
		_, heat, _ := e.store.Sauna(context.Background())
		contains(page, "<strong>"+heat.Start.Local().Add(time.Hour).Format("15:04")+"</strong>")
		if path != "/sauna/enter" {
			t.Error(path)
		}
	}
	if since, _ := e.store.OpenSauna(context.Background(), petr); since != nil {
		t.Fatal("entered without a confirmation")
	}
	p.post("/sauna/enter", "sure", "yes")
	_, _, page = p.get("/qr/sauna/enter")
	contains(page, "V sauně už jsi")
	_, _, page = v.get("/qr/sauna/heat")
	contains(page, "Sauna už běží, je v ní Petr")
	e.balance(petr, 0)
	e.ago(30 * time.Minute)
	v.get("/qr/sauna/enter")
	e.ago(30 * time.Minute)
	path, _, page = p.get("/qr/sauna/leave")
	if !strings.HasPrefix(path, "/tx/") {
		t.Error(path)
	}
	contains(page, "(1 h), z toho předehřev 20")
	e.about(petr, -(2000 + 3000 + 1500)) // half of preheating, 30 min alone, 30 min together
	e.balance(eva, 0)

	// Eva forgets to scan the exit code
	e.ago(3 * time.Hour)
	if err := e.store.CloseForgottenVisits(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.about(petr, -6500)
	e.about(eva, -(2000 + 1500 + 15000))
	_, _, page = v.get("/qr/sauna/leave")
	contains(page, "V sauně teď nejsi")
	_, _, page = v.get("/history")
	contains(page, "počítají se nejvýš 3 h")

	// and corrects it: she left together with Petr
	sessions, _, _ := e.store.Sauna(context.Background())
	mine, his := sessions[0].Visits[1], sessions[0].Visits[0]
	edit := fmt.Sprintf("/sauna/visits/%d", mine.ID)
	_, _, page = v.post(edit, "from", formatInput(mine.From), "to", formatInput(*his.To))
	contains(page, "Návštěva je upravená")
	if u, _ := e.store.User(context.Background(), eva); u.Balance > -3300 || u.Balance < -3600 {
		t.Error("after the correction:", u.Balance)
	}
	// Petr cannot touch her visit
	for _, path := range []string{edit, edit + "/remove"} {
		if _, status, _ := p.post(path, "from", formatInput(mine.From), "to", ""); status != 404 {
			t.Error("changed a visit of somebody else:", status)
		}
	}
	v.post(edit + "/remove")
	e.balance(eva, 0)
	e.about(petr, -(4000 + 6000))
}

func TestSaunaForOthers(t *testing.T) {
	e := newEnv(t)
	petr, eva, jan := e.addUser("Petr", false), e.addUser("Eva", false), e.addUser("Jan", false)
	e.addUser("Boss", true)
	id := func(n int64) string { return fmt.Sprint(n) }
	p, v := e.loggedIn("Petr"), e.loggedIn("Eva")
	noon := time.Now().Add(-5 * time.Hour).Truncate(time.Minute)
	clock := func(minutes int) string { return formatInput(noon.Add(time.Duration(minutes) * time.Minute)) }

	form := []string{"from", clock(0), "to", clock(60), "person", id(petr), "person", id(eva)}
	if _, status, page := p.post("/sauna/new", form...); status != 200 || !strings.Contains(page, "Zapnutí nikdo nezapsal") {
		t.Fatal(status, page)
	}
	e.balance(petr, -6000) // an hour of assumed preheating and an hour inside, all divided by two
	e.balance(eva, -6000)
	if _, status, page := p.post("/sauna/new", form...); status != 400 || !strings.Contains(page, "už tam jedna návštěva je") {
		t.Error("saved twice:", status)
	}
	for name, bad := range map[string][]string{
		"nobody":     {"from", clock(100), "to", clock(120)},
		"backwards":  {"from", clock(120), "to", clock(100), "person", id(jan)},
		"too long":   {"from", clock(100), "to", clock(281), "person", id(jan)},
		"future":     {"from", clock(200), "to", clock(301), "person", id(jan)},
		"old, open":  {"from", clock(100), "to", "", "person", id(jan)},
		"no start":   {"from", "", "to", clock(100), "person", id(jan)},
		"wrong user": {"from", clock(0), "to", clock(60), "person", "999999"},
		"one of two": {"from", clock(30), "to", clock(90), "person", id(jan), "person", id(eva)},
	} {
		if _, status, _ := p.post("/sauna/new", bad...); status != 400 {
			t.Errorf("%s: %d", name, status)
		}
	}
	e.balance(jan, 0)

	// Petr notes somebody who came to the same heating, which makes it cheaper for the others
	p.post("/sauna/new", "from", clock(30), "to", clock(60), "person", id(jan))
	e.balance(petr, -(2000 + 1500 + 1000))
	e.balance(jan, -(2000 + 1000))
	if _, _, page := e.loggedIn("Jan").get("/history"); !strings.Contains(page, "Kdo zapsal: Petr") {
		t.Error(page)
	}

	sessions, _, _ := e.store.Sauna(context.Background())
	find := func(user int64) *Visit {
		i := slices.IndexFunc(sessions[0].Visits, func(v *Visit) bool { return v.UserID == user })
		return sessions[0].Visits[i]
	}
	// the time of turning on: too early, after the first entry, and right
	for _, bad := range []int{-121, 1} {
		v.post("/sauna/heat/time", "visit", id(find(jan).ID), "start", clock(bad))
	}
	e.balance(jan, -3000)
	v.post("/sauna/heat/time", "visit", id(find(jan).ID), "start", clock(-60))
	e.balance(jan, -3000)
	v.post("/sauna/heat/time", "visit", id(find(jan).ID), "start", clock(-90)) // somebody else already did
	e.balance(jan, -3000)
	sessions, _, _ = e.store.Sauna(context.Background())
	v.post("/sauna/heat/time", "heat", id(sessions[0].Heat.ID), "start", clock(-90))
	e.balance(jan, -4000)
	v.post("/sauna/heat/time", "heat", id(sessions[0].Heat.ID), "start", clock(200))
	e.balance(jan, -4000)
	v.post("/sauna/heat/cancel", "heat", id(sessions[0].Heat.ID))
	e.balance(jan, -4000)

	// Jan removes a visit that did not happen; Petr corrects what he wrote for Eva
	e.loggedIn("Jan").post(fmt.Sprintf("/sauna/visits/%d/remove", find(jan).ID))
	e.balance(jan, 0)
	e.balance(eva, -7500)
	p.post(fmt.Sprintf("/sauna/visits/%d", find(eva).ID), "from", clock(0), "to", clock(30))
	e.balance(eva, -(4500 + 1500))
	e.balance(petr, -(4500 + 1500 + 3000))

	// admins change everything, through the list of transactions as well
	admin := e.loggedIn("Boss")
	if path, _, _ := admin.get(fmt.Sprintf("/admin/transactions/%d", find(eva).ID)); path != fmt.Sprintf("/sauna/visits/%d", find(eva).ID) {
		t.Error(path)
	}
	admin.post(fmt.Sprintf("/admin/transactions/%d/remove", find(eva).ID))
	e.balance(eva, 0)
	e.balance(petr, -(9000 + 6000))
}

func TestSaunaContinues(t *testing.T) {
	e := newEnv(t) // 60 Kč per hour
	ctx := context.Background()
	petr := e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	visits := func(want int) []*Visit {
		t.Helper()
		sessions, _, err := e.store.Sauna(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var all []*Visit
		for _, s := range sessions {
			all = append(all, s.Visits...)
		}
		if len(all) != want {
			t.Fatalf("%d visits, want %d", len(all), want)
		}
		return all
	}
	enter := func() string {
		t.Helper()
		_, _, page := b.post("/sauna/enter", "sure", "yes")
		return page
	}
	enter()
	e.ago(30 * time.Minute)
	b.post("/sauna/leave")
	e.about(petr, -(6000 + 3000)) // an hour of assumed preheating and 30 minutes inside
	e.ago(14 * time.Minute)
	if page := enter(); !strings.Contains(page, "Pokračuješ v předchozí návštěvě") {
		t.Error(page)
	}
	e.balance(petr, 0) // paid again when leaving
	e.ago(6 * time.Minute)
	b.post("/sauna/leave")
	visits(1)
	e.about(petr, -(6000 + 5000)) // the 14 minutes outside count too

	// after more than 15 minutes it is another visit and another heating
	e.ago(16 * time.Minute)
	enter()
	e.ago(10 * time.Minute)
	b.post("/sauna/leave")
	visits(2)
	sessions, _, _ := e.store.Sauna(ctx)
	if len(sessions) != 2 {
		t.Error("the sauna was off, but the heating goes on")
	}

	// turning the sauna on again means that it was off
	if _, err := e.store.db.Exec(ctx, `INSERT INTO sauna_heats (turned_on) VALUES (now())`); err != nil {
		t.Fatal(err)
	}
	e.ago(3 * time.Minute)
	if page := enter(); strings.Contains(page, "Pokračuješ") {
		t.Error("continued a visit from another heating")
	}
	all := visits(3)
	if all[2].To != nil || all[1].To == nil {
		t.Error("a wrong visit is open")
	}

	// whoever was sent out by the limit starts a new visit
	e.ago(3*time.Hour + 5*time.Minute)
	if page := enter(); strings.Contains(page, "Pokračuješ") {
		t.Error("continued a visit that is too long")
	}
	visits(4)

	// visits from before the change keep the break of 30 minutes, and so their prices
	if _, err := e.store.db.Exec(ctx, `DELETE FROM sauna_heats; UPDATE sauna_visits SET max_break = 30`); err != nil {
		t.Fatal(err)
	}
	if sessions, _, _ := e.store.Sauna(ctx); len(sessions[0].Visits) < 2 {
		t.Error("an old heating was split")
	}
}

func TestSaunaJoinedAfterBreak(t *testing.T) {
	e := newEnv(t) // 60 Kč per hour
	ctx := context.Background()
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	p, v := e.loggedIn("Petr"), e.loggedIn("Eva")
	p.post("/sauna/enter", "sure", "yes")
	e.ago(30 * time.Minute)
	p.post("/sauna/leave")
	e.ago(10 * time.Minute)

	// it is empty, but still counts as on
	if _, _, page := v.get("/sauna"); !strings.Contains(page, "ještě teplá") || strings.Contains(page, "Zapínám saunu") {
		t.Error(page)
	}
	if _, _, page := v.get("/qr/sauna/heat"); !strings.Contains(page, "stačí vstoupit") {
		t.Error("turned on a sauna that is on")
	}
	if path, _, page := v.get("/qr/sauna/enter"); path != "/sauna" || !strings.Contains(page, "Užij si saunu") {
		t.Error("a warning before a hot sauna:", path)
	}
	e.ago(20 * time.Minute)
	v.post("/sauna/leave")
	sessions, _, _ := e.store.Sauna(ctx)
	if len(sessions) != 1 || sessions[0].People != 2 {
		t.Fatal("Eva did not join the heating:", len(sessions))
	}
	// an hour of preheating and the 10 empty minutes are divided by two
	e.about(petr, -(3500 + 3000))
	e.about(eva, -(3500 + 2000))

	e.ago(16 * time.Minute)
	if _, _, page := v.get("/qr/sauna/heat"); !strings.Contains(page, "Sauna se předehřívá") {
		t.Error("cannot turn it on after the break", page)
	}
}

func TestSaunaEnterWarning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	p, v := e.loggedIn("Petr"), e.loggedIn("Eva")
	inside := func(id int64) bool {
		since, err := e.store.OpenSauna(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return since != nil
	}
	// the sauna is off
	if path, _, page := p.post("/sauna/enter"); path != "/sauna/enter" || !strings.Contains(page, "Nikdo nezapsal, že saunu zapnul") || inside(petr) {
		t.Error(path, page)
	}
	p.post("/sauna/heat")
	if _, _, page := p.get("/sauna"); !strings.Contains(page, "Sauna bude připravená v") {
		t.Error("does not say when it will be ready", page)
	}
	e.ago(50 * time.Minute)
	p.post("/sauna/enter", "sure", "yes")
	if !inside(petr) {
		t.Fatal("the confirmation did not work")
	}
	// it is still heating for the next one, even though somebody is inside
	if path, _, _ := v.post("/sauna/enter"); path != "/sauna/enter" || inside(eva) {
		t.Error("no warning for the second one:", path)
	}
	e.ago(10 * time.Minute)
	if path, _, _ := v.get("/sauna/enter"); path != "/sauna" {
		t.Error("warned after an hour:", path)
	}
	if _, _, page := v.get("/sauna"); strings.Contains(page, "Sauna bude připravená v") {
		t.Error("still heating after an hour")
	}
	v.get("/qr/sauna/enter")
	if !inside(eva) {
		t.Error("did not enter a hot sauna at once")
	}
}

func TestSaunaTurnOnAndCancel(t *testing.T) {
	e := newEnv(t)
	e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	b.post("/sauna/heat")
	_, waiting, _ := e.store.Sauna(context.Background())
	heat := fmt.Sprint(waiting.ID)
	b.post("/sauna/heat/time", "heat", heat, "start", formatInput(time.Now().Add(-50*time.Minute)))
	if _, w, _ := e.store.Sauna(context.Background()); w == nil || time.Since(w.Start) < 49*time.Minute {
		t.Error("the time was not corrected")
	}
	b.post("/sauna/heat/time", "heat", heat, "start", formatInput(time.Now().Add(-5*time.Hour)))
	if _, w, _ := e.store.Sauna(context.Background()); w == nil {
		t.Error("accepted a time that makes the heating forgotten")
	}
	b.post("/sauna/heat/cancel", "heat", heat)
	if _, w, _ := e.store.Sauna(context.Background()); w != nil {
		t.Error("was not cancelled")
	}
}

func TestSaunaUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var ids []int64
	for i := range 6 {
		ids = append(ids, e.addUser(fmt.Sprintf("User%d", i), false))
	}
	start := time.Now().Add(-10 * time.Hour)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			a, b := ids[i%6], ids[(i+1)%6]
			from := start.Add(time.Duration(i) * 10 * time.Minute)
			to := from.Add(9 * time.Minute)
			if err := e.store.AddVisits(ctx, a, []int64{b, a}, from, &to, 6000); err != nil {
				t.Error(err)
			}
			payer, _ := e.store.User(ctx, b)
			if _, err := e.store.AddShared(ctx, payer, fmt.Sprint(i), "x", "", []Share{{a, 100}, {b, 100}}); err != nil {
				t.Error(err)
			}
			if _, err := e.store.EnterSauna(ctx, a, 6000); err != nil && !errors.Is(err, errInside) {
				t.Error(err)
			}
			if _, err := e.store.LeaveSauna(ctx, a); err != nil && !errors.Is(err, errNotFound) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	sessions, _, err := e.store.Sauna(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cost, balances Money
	for _, s := range sessions {
		cost += s.Total
	}
	for _, id := range ids {
		u, _ := e.store.User(ctx, id)
		e.balance(id, u.Balance)
		balances += u.Balance
	}
	if cost == 0 || balances != -cost {
		t.Errorf("the sauna cost %s, people paid %s", cost, -balances)
	}
}

func TestSaunaPriceChange(t *testing.T) {
	e := newEnv(t) // 60 Kč per hour
	ctx := context.Background()
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	e.addUser("Boss", true)
	p, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	noon := time.Now().Add(-8 * time.Hour).Truncate(time.Minute)
	add := func(user int64, from, to int) {
		t.Helper()
		clock := func(m int) string { return formatInput(noon.Add(time.Duration(m) * time.Minute)) }
		if _, status, page := p.post("/sauna/new", "from", clock(from), "to", clock(to), "person", fmt.Sprint(user)); status != 200 {
			t.Fatal(page)
		}
	}
	add(petr, 0, 60)
	e.balance(petr, -12000)

	if _, status, _ := p.post("/admin/mlsnik/sauna", "price", "1"); status != 404 {
		t.Error("a user changed the price:", status)
	}
	for _, bad := range []string{"", "0", "-5", "abc"} {
		if _, _, page := admin.post("/admin/mlsnik/sauna", "price", bad); !strings.Contains(page, `class="flash bad"`) {
			t.Error("accepted", bad)
		}
	}
	if path, _, page := admin.post("/admin/mlsnik/sauna", "price", "120"); path != "/admin/mlsnik" || !strings.Contains(page, `value="120"`) {
		t.Error(path, page)
	}
	e.balance(petr, -12000)
	if _, _, page := p.get("/sauna"); !strings.Contains(page, "120\u00a0Kč") {
		t.Error("the page has another price")
	}
	if _, _, page := admin.get("/admin/qr"); !strings.Contains(page, "120 Kč/h") {
		t.Error("the QR code has another price")
	}

	// somebody noted later, but there earlier, does not make the old heating more expensive
	add(eva, -60, 0)
	e.balance(petr, -(3000 + 6000))
	e.balance(eva, -(3000 + 6000))
	add(petr, 200, 260) // the next heating costs the new price
	e.balance(petr, -(9000 + 12000 + 12000))
	if err := e.store.ImportPrice(ctx, saunaPrice, 6000); err != nil {
		t.Error(err)
	}
	if price, _ := e.store.Price(ctx, saunaPrice); price != 12000 {
		t.Error("the file changed the price back:", price)
	}
	if err := e.store.ImportPrice(ctx, "nothing", 0); err == nil {
		t.Error("started without a price")
	}
}

// ---- corrections by admins ----

func TestAdminEditsTransactions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addUser("Boss", true)
	petr, eva, jan := e.addUser("Petr", false), e.addUser("Eva", false), e.addUser("Jan", false)
	user, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	id := func(n int64) string { return fmt.Sprint(n) }
	page := func(n int64) string { return fmt.Sprintf("/admin/transactions/%d", n) }

	user.post("/buy/mlsnik", "item", "1")
	txs, _ := e.store.Transactions(ctx, petr, 0, 1)
	snack := txs[0].ID
	form := []string{"user", id(petr), "direction", "charge", "amount", "20", "name", "Tatranka XL", "created", "2026-01-10T18:00"}
	for _, path := range []string{page(snack), page(snack) + "/remove"} {
		if _, status, _ := user.post(path, form...); status != 404 {
			t.Error("a user edited a transaction:", status)
		}
	}
	e.balance(petr, -1500)
	if _, _, body := admin.get(page(snack)); !strings.Contains(body, `value="Tatranka"`) || !strings.Contains(body, `value="15"`) {
		t.Error(body)
	}
	admin.post(page(snack), form...)
	e.balance(petr, -2000)
	got, _ := e.store.AnyTransaction(ctx, snack)
	if got.Name != "Tatranka XL" || formatInput(got.CreatedAt) != "2026-01-10T18:00" || got.EditedAt == nil {
		t.Errorf("%+v", got)
	}
	for _, bad := range [][2]string{{"amount", "x"}, {"amount", "0"}, {"direction", ""}, {"name", ""}, {"created", "2999-01-01T10:00"}, {"created", ""}, {"user", "99999"}} {
		f := slices.Clone(form)
		f[slices.Index(f, bad[0])+1] = bad[1]
		if _, _, body := admin.post(page(snack), f...); !strings.Contains(body, `class="flash bad"`) {
			t.Error("accepted", bad)
		}
	}
	e.balance(petr, -2000)
	form[1] = id(eva) // it was Eva's
	admin.post(page(snack), form...)
	e.balance(petr, 0)
	e.balance(eva, -2000)
	admin.post(page(snack) + "/remove")
	e.balance(eva, 0)

	// a shared payment stays balanced
	p, _ := e.store.User(ctx, petr)
	paid, err := e.store.AddShared(ctx, p, "r", "Pizza", "", []Share{{petr, 5000}, {eva, 5000}})
	if err != nil {
		t.Fatal(err)
	}
	txs, _ = e.store.Transactions(ctx, eva, 0, 1)
	if _, _, body := admin.get(page(txs[0].ID)); !strings.Contains(body, "Upravit rozdělenou platbu") {
		t.Error(body)
	}
	admin.post(page(txs[0].ID), "name", "Pizza", "description", "velká", "created", "2026-01-10T18:00",
		"share_"+id(petr), "", "share_"+id(eva), "70,50", "share_"+id(jan), "30")
	e.balance(petr, 10050)
	e.balance(eva, -7050)
	e.balance(jan, -3000)
	admin.post(page(paid), "name", "Pizza", "created", "2026-01-10T18:00", "share_"+id(eva), "")
	e.balance(petr, 10050)
	admin.post(page(paid) + "/remove")
	for _, u := range []int64{petr, eva, jan} {
		e.balance(u, 0)
	}

	// records without money keep it that way
	user.post("/arrive")
	txs, _ = e.store.Transactions(ctx, petr, 0, 1)
	admin.get(page(txs[0].ID))
	admin.post(page(txs[0].ID), "name", "Příjezd", "created", "2026-01-10T18:00", "direction", "credit", "amount", "50", "user", id(eva))
	if got, _ := e.store.AnyTransaction(ctx, txs[0].ID); got.Amount != 0 || got.UserID != petr || got.EditedAt == nil {
		t.Errorf("%+v", got)
	}
}
