package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Items of Mlsník and drinks (Bezinka) are in the database, because admins edit them in the
// app and the app cannot write to data/. The lists in prices.json only fill an empty installation.
//
// The kind of an item, "mlsnik" or "bezinka", is also the kind of the transactions for it.

// itemCode identifies an item in addresses and forms. Drinks have it in their printed QR codes,
// so those from prices.json keep the code they had there.
const itemCode = `CASE WHEN kind = 'bezinka' THEN coalesce(code, 'd' || id) ELSE id::text END`

// ImportItems takes over the items from prices.json.
func (s *Store) ImportItems(ctx context.Context, kind string, items []Item) error {
	return s.importOnce(ctx, kind, func(tx pgx.Tx) error {
		for _, it := range items {
			if _, err := tx.Exec(ctx, `INSERT INTO mlsnik_items (kind, code, name, price)
				VALUES ($1, CASE WHEN $1 = 'bezinka' THEN $2 END, $3, $4)`, kind, it.Code, it.Name, it.Price); err != nil {
				return err
			}
		}
		log.Printf("took over %d items (%s) from prices.json, from now on they are edited in the app", len(items), kind)
		return nil
	})
}

// importOnce runs take only the first time. Later the admins decide, even if they remove everything.
func (s *Store) importOnce(ctx context.Context, what string, take func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO imported (what) VALUES ($1) ON CONFLICT DO NOTHING`, what)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return take(tx)
	})
}

func (s *Store) Items(ctx context.Context, kind string) ([]Item, error) {
	rows, _ := s.db.Query(ctx, `SELECT `+itemCode+` AS item, name, price FROM mlsnik_items WHERE kind = $1 ORDER BY id`, kind)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Item])
}

func (s *Store) Item(ctx context.Context, kind, code string) (Item, error) {
	rows, _ := s.db.Query(ctx, `SELECT `+itemCode+`, name, price FROM mlsnik_items WHERE kind = $1 AND `+itemCode+` = $2`, kind, code)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Item])
}

// changeItems runs change and refuses the result if two items have the same name.
func (s *Store) changeItems(ctx context.Context, change func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE mlsnik_items IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if err := change(tx); err != nil {
			return err
		}
		var name string
		err := tx.QueryRow(ctx, `SELECT min(name) FROM mlsnik_items GROUP BY kind, lower(name) HAVING count(*) > 1 LIMIT 1`).Scan(&name)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return userError("Položka „" + name + "“ by tam byla dvakrát.")
	})
}

func (s *Store) AddItem(ctx context.Context, kind string, it Item) error {
	return s.changeItems(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO mlsnik_items (kind, name, price) VALUES ($1, $2, $3)`, kind, it.Name, it.Price)
		return err
	})
}

// SaveItems changes and removes items. Those that another admin removed meanwhile stay removed.
func (s *Store) SaveItems(ctx context.Context, kind string, changed []Item, removed []string) error {
	return s.changeItems(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM mlsnik_items WHERE kind = $1 AND `+itemCode+` = ANY($2)`, kind, removed); err != nil {
			return err
		}
		for _, it := range changed {
			if _, err := tx.Exec(ctx, `UPDATE mlsnik_items SET name = $3, price = $4 WHERE kind = $1 AND `+itemCode+` = $2`,
				kind, it.Code, it.Name, it.Price); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- admin page ----

// itemRow is an item as typed in the form.
type itemRow struct {
	Code, Name, Price string
	Remove            bool
}

// itemList is one of the two lists on the page.
type itemList struct {
	Kind            string
	Action          string // where its forms go
	Rows            []itemRow
	New             itemRow
	Error, NewError string
}

const (
	mlsnikAction = "/admin/mlsnik"
	drinksAction = "/admin/mlsnik/drinks"
)

func (a *App) adminMlsnik(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.showItems(w, r, u, itemList{})
}

// showItems renders the page with the stored items. The list in which there was a problem comes
// in typed, as it was sent; its Rows are nil if the problem was in the form for a new item.
func (a *App) showItems(w http.ResponseWriter, r *http.Request, u *User, typed itemList) error {
	lists := []itemList{{Kind: "mlsnik", Action: mlsnikAction}, {Kind: "bezinka", Action: drinksAction}}
	for i := range lists {
		l := &lists[i]
		if l.Kind == typed.Kind {
			typed.Action = l.Action
			*l = typed
		}
		if l.Rows != nil {
			continue
		}
		items, err := a.store.Items(r.Context(), l.Kind)
		if err != nil {
			return err
		}
		for _, it := range items {
			l.Rows = append(l.Rows, itemRow{Code: it.Code, Name: it.Name, Price: it.Price.String()})
		}
	}
	sauna, err := a.store.Price(r.Context(), saunaPrice)
	if err != nil {
		return err
	}
	lunch, err := a.store.Price(r.Context(), lunchPrice)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if typed.Error != "" || typed.NewError != "" {
		status = http.StatusBadRequest
	}
	return a.render(w, r, u, status, "admin_mlsnik", "Úprava Mlsníku", struct {
		Lists []itemList
		// Single prices, which need no page of their own. That of the sauna is per hour.
		Lunch, Sauna Money
	}{lists, lunch, sauna})
}

func (row itemRow) parse() (Item, error) {
	it := Item{Code: row.Code, Name: strings.Join(strings.Fields(row.Name), " ")}
	if it.Name == "" {
		return it, userError("Každá položka musí mít název.")
	}
	if len([]rune(it.Name)) > 200 {
		return it, userError("Název položky je moc dlouhý.")
	}
	var err error
	if it.Price, err = ParseMoney(strings.TrimSpace(row.Price)); err != nil {
		return it, userError(it.Name + ": " + err.Error() + ".")
	}
	if it.Price == 0 {
		return it, userError(it.Name + ": cena musí být vyšší než nula.")
	}
	return it, nil
}

func (a *App) adminAddItem(kind string) handler {
	return func(w http.ResponseWriter, r *http.Request, u *User) error {
		l := itemList{Kind: kind, New: itemRow{Name: r.PostFormValue("name"), Price: r.PostFormValue("price")}}
		it, err := l.New.parse()
		if err == nil {
			err = a.store.AddItem(r.Context(), kind, it)
		}
		var ue userError
		if errors.As(err, &ue) {
			l.NewError = ue.Error()
			return a.showItems(w, r, u, l)
		}
		if err != nil {
			return err
		}
		log.Printf("admin %d added %s for %s (%s)", u.ID, it.Name, it.Price, kind)
		message := "Přidáno: " + it.Name + "."
		if kind == "bezinka" {
			message += " Kód k vytištění je v sekci QR kódy."
		}
		return a.redirect(w, r, mlsnikAction, message)
	}
}

func (a *App) adminSaveItems(kind string) handler {
	return func(w http.ResponseWriter, r *http.Request, u *User) error {
		if err := r.ParseForm(); err != nil {
			return userError("Formulář se nepodařilo přečíst.")
		}
		items, err := a.store.Items(r.Context(), kind)
		if err != nil {
			return err
		}
		l := itemList{Kind: kind}
		var changed []Item
		var removed, notes []string
		for _, old := range items {
			if !r.PostForm.Has("name_" + old.Code) {
				// another admin added it after this page was opened
				l.Rows = append(l.Rows, itemRow{Code: old.Code, Name: old.Name, Price: old.Price.String()})
				continue
			}
			row := itemRow{Code: old.Code, Name: r.PostForm.Get("name_" + old.Code), Price: r.PostForm.Get("price_" + old.Code),
				Remove: r.PostForm.Get("remove_"+old.Code) == "yes"}
			l.Rows = append(l.Rows, row)
			if row.Remove {
				removed = append(removed, old.Code)
				notes = append(notes, "removed "+old.Name)
				continue
			}
			it, err := row.parse()
			if err != nil {
				if l.Error == "" {
					l.Error = err.Error()
				}
				continue
			}
			if it != old {
				changed = append(changed, it)
				notes = append(notes, old.Name+" "+old.Price.String()+" -> "+it.Name+" "+it.Price.String())
			}
		}
		if l.Error != "" {
			return a.showItems(w, r, u, l)
		}
		err = a.store.SaveItems(r.Context(), kind, changed, removed)
		var ue userError
		if errors.As(err, &ue) {
			l.Error = ue.Error()
			return a.showItems(w, r, u, l)
		}
		if err != nil {
			return err
		}
		if len(notes) == 0 {
			return a.redirect(w, r, mlsnikAction, "Nic se nezměnilo.")
		}
		log.Printf("admin %d changed %s: %s", u.ID, kind, strings.Join(notes, ", "))
		message := "Uloženo."
		if kind == "bezinka" && len(changed) > 0 {
			message += " Na vytištěných QR kódech zůstaly staré názvy a ceny, proto je vytiskni znovu."
		}
		return a.redirect(w, r, mlsnikAction, message)
	}
}
