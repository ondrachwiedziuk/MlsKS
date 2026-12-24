package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// The sauna costs the same per hour no matter how many people are inside, so its cost is
// divided. One heating lasts from turning the sauna on until it is left to cool down:
//
//   - every moment somebody is inside is paid equally by those who are inside. Inside means in
//     the room with the sauna, so cooling down between rounds is a part of the visit,
//   - the preheating, and breaks when the room is empty, are paid equally by everyone who came.
//
// Heatings are not stored. They follow from the visits and from the times when somebody
// turned the sauna on, so correcting either of them later corrects all the prices.
const (
	saunaCap   = 3 * time.Hour    // the longest visit; whoever forgets to leave is gone by then
	saunaBreak = 15 * time.Minute // empty for longer means that the sauna was off; who returns sooner continues their visit
	minPreheat = time.Hour        // people are warned before this; also assumed when nobody noted turning it on
	maxPreheat = 2 * time.Hour    // nobody came for longer: that heating is forgotten
)

// Visit is one stay in the sauna. It belongs to the transaction with the same id.
type Visit struct {
	ID, UserID    int64
	Name          string
	From          time.Time
	To            *time.Time // nil while inside
	Capped        bool       // ended by saunaCap
	PerHour       Money
	Assumed       int   // minutes of preheating, when nobody noted it
	MaxBreak      int   // minutes; saunaBreak at the time of the visit
	EnteredBy     int64 // who noted the visit
	EnteredByName string

	Price   Money // the whole price, up to now while inside
	Preheat Money // the part of Price for preheating and breaks

	kind, description string // as stored in the transaction
	amount            Money
}

func (v *Visit) end(now time.Time) time.Time {
	if v.To != nil {
		return *v.To
	}
	end := v.From.Add(saunaCap)
	if now.Before(end) {
		end = now
	}
	if end.Before(v.From) {
		end = v.From
	}
	return end
}

// Heat is the moment when somebody turned the sauna on.
type Heat struct {
	ID    int64
	Start time.Time
	By    string
}

type Session struct {
	Heat       *Heat     // nil when nobody noted it and Start is only assumed
	Start      time.Time // turned on
	First, End time.Time // the first entry and the last leaving, or now
	Visits     []*Visit
	People     int
	Shared     time.Duration // preheating and breaks
	Total      Money
}

func (s *Session) Preheat() time.Duration { return s.First.Sub(s.Start) }
func (s *Session) Breaks() time.Duration  { return s.Shared - s.Preheat() }

func (s *Session) has(visit int64) bool {
	return slices.ContainsFunc(s.Visits, func(v *Visit) bool { return v.ID == visit })
}

// saunaSessions divides the visits into heatings and prices them, oldest first. Both lists
// must be sorted by time. waiting is a heating that nobody has come to yet.
func saunaSessions(visits []*Visit, heats []*Heat, now time.Time) (sessions []*Session, waiting *Heat) {
	var s *Session
	var heat *Heat // the latest one before the visit
	next := 0
	for _, v := range visits {
		for next < len(heats) && !heats[next].Start.After(v.From) {
			heat = heats[next]
			next++
		}
		// Turning it on while people are inside means nothing.
		fresh := heat != nil && v.From.Sub(heat.Start) <= maxPreheat &&
			(s == nil || heat != s.Heat && !heat.Start.Before(s.End))
		if fresh || s == nil || v.From.Sub(s.End) > time.Duration(v.MaxBreak)*time.Minute {
			previous := s
			s = &Session{First: v.From, End: v.From}
			if fresh {
				s.Heat, s.Start = heat, heat.Start
			} else {
				s.Start = v.From.Add(-time.Duration(v.Assumed) * time.Minute)
				if previous != nil && s.Start.Before(previous.End) {
					s.Start = previous.End
				}
			}
			sessions = append(sessions, s)
		}
		s.Visits = append(s.Visits, v)
		if end := v.end(now); end.After(s.End) {
			s.End = end
		}
	}
	for _, s := range sessions {
		s.divide(now)
	}
	if len(heats) > 0 {
		last := heats[len(heats)-1]
		if now.Sub(last.Start) <= maxPreheat && (s == nil || last != s.Heat && !last.Start.Before(s.End)) {
			waiting = last
		}
	}
	return sessions, waiting
}

// heatingSince tells since when the sauna has been on. known is false when nobody noted it;
// on is false when it is off, as far as we know.
func heatingSince(sessions []*Session, waiting *Heat, now time.Time) (since time.Time, known, on bool) {
	if waiting != nil {
		return waiting.Start, true, true
	}
	if len(sessions) == 0 {
		return since, false, false
	}
	last := sessions[len(sessions)-1]
	if now.Sub(last.End) > saunaBreak {
		return since, false, false
	}
	return last.Start, last.Heat != nil, true
}

// divide sets the prices. They always add up to the cost of the whole heating.
func (s *Session) divide(now time.Time) {
	// The visit noted first decides the price, so adding an earlier one after a change of
	// the price does not change what the others already paid.
	oldest := slices.MinFunc(s.Visits, func(a, b *Visit) int { return cmp.Compare(a.ID, b.ID) })
	perSecond := float64(oldest.PerHour) / 3600
	var times []time.Time
	for _, v := range s.Visits {
		times = append(times, v.From, v.end(now))
	}
	slices.SortFunc(times, time.Time.Compare)
	cost := make([]float64, len(s.Visits))
	s.Shared = s.Preheat()
	for i := 1; i < len(times); i++ {
		length := times[i].Sub(times[i-1])
		if length == 0 {
			continue
		}
		var inside []int
		for j, v := range s.Visits {
			if !v.From.After(times[i-1]) && !v.end(now).Before(times[i]) {
				inside = append(inside, j)
			}
		}
		if len(inside) == 0 {
			s.Shared += length
		}
		for _, j := range inside {
			cost[j] += perSecond * length.Seconds() / float64(len(inside))
		}
	}

	// Everyone pays one share, no matter how many times they went in.
	var first []int
	seen := map[int64]bool{}
	for i, v := range s.Visits {
		v.Preheat = 0
		if !seen[v.UserID] {
			seen[v.UserID] = true
			first = append(first, i)
		}
	}
	s.People = len(first)
	share := perSecond * s.Shared.Seconds() / float64(s.People)
	for _, i := range first {
		cost[i] += share
		s.Visits[i].Preheat = Money(math.Round(share))
	}

	// Round down and give what is left to those who lost the most by it.
	s.Total = Money(math.Round(perSecond * s.End.Sub(s.Start).Seconds()))
	left := s.Total
	order := make([]int, len(cost))
	for i, c := range cost {
		s.Visits[i].Price = Money(math.Floor(c + 1e-6))
		left -= s.Visits[i].Price
		order[i] = i
	}
	lost := func(i int) float64 { return cost[i] - float64(s.Visits[i].Price) }
	slices.SortStableFunc(order, func(a, b int) int {
		// differences below the precision of the calculation do not count
		return int(math.Round((lost(b) - lost(a)) * 1e6))
	})
	for i := 0; i < int(left); i++ {
		s.Visits[order[i%len(order)]].Price++
	}
}

func (v *Visit) describe() string {
	var s string
	if v.To == nil {
		s = "Uvnitř od " + v.From.Local().Format("2. 1. 15:04")
	} else {
		s = fmt.Sprintf("%s (%s)", formatSpan(v.From, *v.To), formatDuration(v.To.Sub(v.From)))
		if v.Preheat > 0 {
			s += ", z toho předehřev " + v.Preheat.String()
		}
		if v.Capped {
			s += " · počítají se nejvýš " + formatDuration(v.To.Sub(v.From)) // the limit at that time
		}
	}
	if v.EnteredBy != 0 && v.EnteredBy != v.UserID {
		s += " · Kdo zapsal: " + v.EnteredByName
	}
	return s
}

func formatSpan(from, to time.Time) string {
	from, to = from.Local(), to.Local()
	end := "15:04"
	if from.YearDay() != to.YearDay() || from.Year() != to.Year() {
		end = "2. 1. 15:04"
	}
	return from.Format("2. 1. 15:04") + " – " + to.Format(end)
}

// ---- database ----

var errInside = errors.New("already inside")

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadSauna(ctx context.Context, q querier, now time.Time) ([]*Session, *Heat, error) {
	rows, _ := q.Query(ctx, `SELECT t.id, t.user_id, u.name, v.came, v.gone, v.capped, v.per_hour, v.assumed_preheat, v.max_break,
			coalesce(v.entered_by, 0), coalesce(e.name, ''), t.kind, t.description, t.amount
		FROM sauna_visits v JOIN transactions t ON t.id = v.transaction_id JOIN users u ON u.id = t.user_id
		LEFT JOIN users e ON e.id = v.entered_by ORDER BY v.came, t.id`)
	visits, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Visit, error) {
		var v Visit
		err := row.Scan(&v.ID, &v.UserID, &v.Name, &v.From, &v.To, &v.Capped, &v.PerHour, &v.Assumed, &v.MaxBreak,
			&v.EnteredBy, &v.EnteredByName, &v.kind, &v.description, &v.amount)
		return &v, err
	})
	if err != nil {
		return nil, nil, err
	}
	rows, _ = q.Query(ctx, `SELECT h.id, h.turned_on, coalesce(u.name, '') FROM sauna_heats h
		LEFT JOIN users u ON u.id = h.turned_on_by ORDER BY h.turned_on, h.id`)
	heats, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Heat, error) {
		var h Heat
		err := row.Scan(&h.ID, &h.Start, &h.By)
		return &h, err
	})
	if err != nil {
		return nil, nil, err
	}
	sessions, waiting := saunaSessions(visits, heats, now)
	return sessions, waiting, nil
}

// Sauna returns all heatings, oldest first, and the one nobody has come to yet, if any.
func (s *Store) Sauna(ctx context.Context) ([]*Session, *Heat, error) {
	return loadSauna(ctx, s.db, time.Now())
}

// changeSauna runs change and then updates the transactions of everyone whose price it affects.
// Changes run one at a time. They lock all users first and in a fixed order, because a
// change of one visit may charge anybody; see lockUsers.
func (s *Store) changeSauna(ctx context.Context, change func(tx pgx.Tx, now time.Time) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sauna'), hashtext(current_schema()))`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users ORDER BY id FOR NO KEY UPDATE`); err != nil {
			return err
		}
		now := time.Now()
		if err := change(tx, now); err != nil {
			return err
		}
		if err := closeForgotten(ctx, tx, now); err != nil {
			return err
		}
		sessions, _, err := loadSauna(ctx, tx, now)
		if err != nil {
			return err
		}
		for _, session := range sessions {
			for _, v := range session.Visits {
				kind, amount, description := "sauna_open", Money(0), v.describe()
				if v.To != nil {
					kind, amount = "sauna", -v.Price
				}
				if kind == v.kind && amount == v.amount && description == v.description {
					continue
				}
				if _, err := tx.Exec(ctx, `UPDATE transactions SET kind = $2, amount = $3, description = $4 WHERE id = $1`,
					v.ID, kind, amount, description); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// closeForgotten ends the visits of people who have been inside for too long.
func closeForgotten(ctx context.Context, tx pgx.Tx, now time.Time) error {
	_, err := tx.Exec(ctx, `WITH closed AS (
			UPDATE sauna_visits SET gone = came + $2::interval, capped = TRUE
			WHERE gone IS NULL AND came + $2::interval <= $1 RETURNING transaction_id)
		UPDATE transactions SET kind = 'sauna' WHERE id IN (SELECT transaction_id FROM closed)`, now, saunaCap)
	return err
}

// CloseForgottenVisits is called regularly, so that people pay even if they never scan the exit code.
func (s *Store) CloseForgottenVisits(ctx context.Context) error {
	var any bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sauna_visits WHERE gone IS NULL AND came + $2::interval <= $1)`,
		time.Now(), saunaCap).Scan(&any)
	if err != nil || !any {
		return err
	}
	return s.changeSauna(ctx, func(pgx.Tx, time.Time) error { return nil })
}

// OpenSauna returns when the user entered the sauna, or nil when they are not inside.
func (s *Store) OpenSauna(ctx context.Context, userID int64) (*time.Time, error) {
	var t time.Time
	err := s.db.QueryRow(ctx, `SELECT v.came FROM sauna_visits v JOIN transactions t ON t.id = v.transaction_id
		WHERE t.user_id = $1 AND v.gone IS NULL`, userID).Scan(&t)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	return &t, err
}

func addVisit(ctx context.Context, tx pgx.Tx, userID, by int64, from time.Time, to *time.Time, perHour Money) error {
	kind := "sauna"
	if to == nil {
		kind = "sauna_open"
	}
	var id int64
	err := tx.QueryRow(ctx, insertTransaction+`ON CONFLICT DO NOTHING RETURNING id`,
		userID, kind, "", "Sauna", "", false, 0).Scan(&id)
	if errors.Is(err, errNotFound) {
		return errInside
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO sauna_visits (transaction_id, came, gone, per_hour, assumed_preheat, max_break, entered_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, from, to, perHour, int(minPreheat.Minutes()), int(saunaBreak.Minutes()), by)
	return err
}

// EnterSauna starts a visit. Whoever left only a short while ago continues the previous one,
// as if they had not left. It returns errInside when the user has not left yet.
func (s *Store) EnterSauna(ctx context.Context, userID int64, perHour Money) (continued bool, err error) {
	err = s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		if err := closeForgotten(ctx, tx, now); err != nil {
			return err
		}
		var last int64
		err := tx.QueryRow(ctx, `SELECT v.transaction_id FROM sauna_visits v JOIN transactions t ON t.id = v.transaction_id
			WHERE t.user_id = $1 AND v.gone >= $2 AND v.came > $3 AND NOT v.capped
				AND NOT EXISTS (SELECT 1 FROM transactions WHERE user_id = $1 AND kind = 'sauna_open')
				AND NOT EXISTS (SELECT 1 FROM sauna_heats h WHERE h.turned_on >= v.gone)
			ORDER BY v.gone DESC LIMIT 1`, userID, now.Add(-saunaBreak), now.Add(-saunaCap)).Scan(&last)
		if errors.Is(err, errNotFound) {
			return addVisit(ctx, tx, userID, userID, now, nil, perHour)
		}
		if err != nil {
			return err
		}
		continued = true
		_, err = tx.Exec(ctx, `UPDATE sauna_visits SET gone = NULL WHERE transaction_id = $1`, last)
		return err
	})
	return
}

// LeaveSauna returns the transaction, or errNotFound when the user is not inside.
func (s *Store) LeaveSauna(ctx context.Context, userID int64) (id int64, err error) {
	err = s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		return tx.QueryRow(ctx, `UPDATE sauna_visits v SET gone = least($2, v.came + $3::interval), capped = $2 > v.came + $3::interval
			FROM transactions t WHERE t.id = v.transaction_id AND t.user_id = $1 AND v.gone IS NULL
			RETURNING t.id`, userID, now, saunaCap).Scan(&id)
	})
	return
}

// checkVisit refuses times that make no sense, and visits when the person already was in the sauna.
// id is the visit being changed, 0 for a new one.
func checkVisit(ctx context.Context, tx pgx.Tx, id, userID int64, from time.Time, to *time.Time, now time.Time) error {
	switch {
	case from.After(now) || to != nil && to.After(now):
		return userError("Vstup ani odchod nemůže být v budoucnosti.")
	case to != nil && !to.After(from):
		return userError("Odchod musí být později než vstup.")
	case to != nil && to.Sub(from) > saunaCap:
		return userError("Jedna návštěva může trvat nejvýš " + formatDuration(saunaCap) + ". Delší rozděl na víc návštěv.")
	case to == nil && now.Sub(from) >= saunaCap:
		return userError("Od vstupu už uběhly " + formatDuration(saunaCap) + ". Vyplň i odchod.")
	}
	end := from.Add(saunaCap)
	if to != nil {
		end = *to
	}
	// People type whole minutes, so an overlap shorter than that is not a mistake.
	var name string
	var came, gone time.Time
	err := tx.QueryRow(ctx, `SELECT u.name, v.came, coalesce(v.gone, v.came + $5::interval)
		FROM sauna_visits v JOIN transactions t ON t.id = v.transaction_id JOIN users u ON u.id = t.user_id
		WHERE t.user_id = $1 AND t.id <> $2 AND v.came < $4 AND coalesce(v.gone, v.came + $5::interval) > $3
			AND least($4, coalesce(v.gone, v.came + $5::interval)) - greatest($3, v.came) >= interval '1 minute'
		ORDER BY v.came LIMIT 1`, userID, id, from, end, saunaCap).Scan(&name, &came, &gone)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return userError(fmt.Sprintf("%s: v tuhle dobu už tam jedna návštěva je (%s).", name, formatSpan(came, gone)))
}

// AddVisits notes the same visit for several people, or for none of them if there is a problem.
func (s *Store) AddVisits(ctx context.Context, by int64, users []int64, from time.Time, to *time.Time, perHour Money) error {
	return s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		if err := closeForgotten(ctx, tx, now); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE id = ANY($1) AND removed_at IS NULL`, users).Scan(&active); err != nil {
			return err
		}
		if active != len(users) {
			return userError(capitalize(errGone.Error()) + ".")
		}
		for _, id := range users {
			if err := checkVisit(ctx, tx, 0, id, from, to, now); err != nil {
				return err
			}
			if err := addVisit(ctx, tx, id, by, from, to, perHour); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) Visit(ctx context.Context, id int64) (*Visit, error) {
	sessions, _, err := s.Sauna(ctx)
	if err != nil {
		return nil, err
	}
	for _, session := range sessions {
		for _, v := range session.Visits {
			if v.ID == id {
				return v, nil
			}
		}
	}
	return nil, errNotFound
}

// SaveVisit changes the times. An empty to means that the person is still inside.
func (s *Store) SaveVisit(ctx context.Context, by int64, v *Visit, from time.Time, to *time.Time) error {
	return s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		if err := checkVisit(ctx, tx, v.ID, v.UserID, from, to, now); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE sauna_visits SET came = $2, gone = $3, capped = FALSE WHERE transaction_id = $1`, v.ID, from, to)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		if by == v.UserID {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE transactions SET edited_at = now() WHERE id = $1`, v.ID)
		return err
	})
}

func (s *Store) RemoveVisit(ctx context.Context, id int64) error {
	return s.changeSauna(ctx, func(tx pgx.Tx, _ time.Time) error {
		tag, err := tx.Exec(ctx, `DELETE FROM transactions WHERE id = $1
			AND EXISTS (SELECT 1 FROM sauna_visits WHERE transaction_id = $1)`, id)
		if err == nil && tag.RowsAffected() == 0 {
			return errNotFound
		}
		return err
	})
}

// TurnOn notes that the sauna starts to heat up.
func (s *Store) TurnOn(ctx context.Context, userID int64) error {
	return s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		if err := closeForgotten(ctx, tx, now); err != nil {
			return err
		}
		sessions, waiting, err := loadSauna(ctx, tx, now)
		if err != nil {
			return err
		}
		if waiting != nil {
			return userError("Sauna už se předehřívá, zapnutá je od " + waiting.Start.Local().Format("15:04") + ".")
		}
		for _, session := range sessions {
			for _, v := range session.Visits {
				if v.To == nil {
					return userError("Sauna už běží, je v ní " + v.Name + ".")
				}
			}
		}
		// For a while after the last one left it is as if it had not been turned off.
		if len(sessions) > 0 {
			if until := sessions[len(sessions)-1].End.Add(saunaBreak); !now.After(until) {
				return userError("Sauna je ještě teplá, do " + until.Local().Format("15:04") + " stačí vstoupit.")
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO sauna_heats (turned_on, turned_on_by) VALUES ($1, $2)`, now, userID)
		return err
	})
}

// SetHeat corrects when the sauna was turned on. heat is 0 when nobody noted it;
// then visit tells which heating it is about.
func (s *Store) SetHeat(ctx context.Context, by, heat, visit int64, start time.Time) error {
	return s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		if start.After(now) {
			return userError("Čas zapnutí nemůže být v budoucnosti.")
		}
		sessions, _, err := loadSauna(ctx, tx, now)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(sessions, func(s *Session) bool {
			return heat != 0 && s.Heat != nil && s.Heat.ID == heat || heat == 0 && s.Heat == nil && s.has(visit)
		})
		if i >= 0 {
			visit = sessions[i].Visits[0].ID
		}
		if heat != 0 {
			tag, err := tx.Exec(ctx, `UPDATE sauna_heats SET turned_on = $2 WHERE id = $1`, heat, start)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errNotFound
			}
		} else {
			if i < 0 {
				return userError("Zapnutí mezitím zapsal někdo jiný.")
			}
			if err := tx.QueryRow(ctx, `INSERT INTO sauna_heats (turned_on, turned_on_by) VALUES ($1, $2) RETURNING id`, start, by).Scan(&heat); err != nil {
				return err
			}
		}
		sessions, waiting, err := loadSauna(ctx, tx, now)
		if err != nil {
			return err
		}
		if i < 0 && waiting != nil && waiting.ID == heat {
			return nil
		}
		for _, s := range sessions {
			if i >= 0 && s.Heat != nil && s.Heat.ID == heat && s.Visits[0].ID == visit {
				return nil
			}
		}
		return userError("Zapnutí může být nejvýš " + formatDuration(maxPreheat) + " před prvním vstupem a až po konci předchozího topení.")
	})
}

// CancelHeat takes back turning the sauna on, as long as nobody has come.
func (s *Store) CancelHeat(ctx context.Context, heat int64) error {
	return s.changeSauna(ctx, func(tx pgx.Tx, now time.Time) error {
		_, waiting, err := loadSauna(ctx, tx, now)
		if err != nil {
			return err
		}
		if waiting == nil || waiting.ID != heat {
			return userError("Tohle zapnutí už zrušit nejde.")
		}
		_, err = tx.Exec(ctx, `DELETE FROM sauna_heats WHERE id = $1`, heat)
		return err
	})
}

// adoptSaunaPrice gives a price to visits that were open during the update from the version
// that did not divide the cost. schema.sql cannot do it, because it runs before the price is known.
func (s *Store) adoptSaunaPrice(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `INSERT INTO sauna_visits (transaction_id, came, per_hour, entered_by)
		SELECT t.id, t.created_at, p.price, t.user_id FROM transactions t, prices p
		WHERE t.kind = 'sauna_open' AND p.name = $1 ON CONFLICT DO NOTHING`, saunaPrice)
	return err
}
