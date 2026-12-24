package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Items of Mlsník are in the database, because admins edit them in the app and the app
// cannot write to data/. The list in prices.json only fills an empty installation.

// ImportMlsnik takes over the items from prices.json.
func (s *Store) ImportMlsnik(ctx context.Context, items []Item) error {
	return s.importOnce(ctx, "mlsnik", func(tx pgx.Tx) error {
		for _, it := range items {
			if _, err := tx.Exec(ctx, `INSERT INTO mlsnik_items (name, price) VALUES ($1, $2)`, it.Name, it.Price); err != nil {
				return err
			}
		}
		log.Printf("took over %d items of Mlsník from prices.json, from now on they are edited in the app", len(items))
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

func scanItem(row pgx.CollectableRow) (Item, error) {
	var it Item
	var id int64
	err := row.Scan(&id, &it.Name, &it.Price)
	it.Code = strconv.FormatInt(id, 10)
	return it, err
}

func (s *Store) MlsnikItems(ctx context.Context) ([]Item, error) {
	rows, _ := s.db.Query(ctx, `SELECT id, name, price FROM mlsnik_items ORDER BY id`)
	return pgx.CollectRows(rows, scanItem)
}

func (s *Store) MlsnikItem(ctx context.Context, code string) (Item, error) {
	id, err := strconv.ParseInt(code, 10, 64)
	if err != nil {
		return Item{}, errNotFound
	}
	rows, _ := s.db.Query(ctx, `SELECT id, name, price FROM mlsnik_items WHERE id = $1`, id)
	return pgx.CollectExactlyOneRow(rows, scanItem)
}

// changeMlsnik runs change and refuses the result if two items have the same name.
func (s *Store) changeMlsnik(ctx context.Context, change func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE mlsnik_items IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if err := change(tx); err != nil {
			return err
		}
		var name string
		err := tx.QueryRow(ctx, `SELECT min(name) FROM mlsnik_items GROUP BY lower(name) HAVING count(*) > 1 LIMIT 1`).Scan(&name)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return userError("Položka „" + name + "“ by tam byla dvakrát.")
	})
}

func (s *Store) AddMlsnikItem(ctx context.Context, it Item) error {
	return s.changeMlsnik(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO mlsnik_items (name, price) VALUES ($1, $2)`, it.Name, it.Price)
		return err
	})
}

// SaveMlsnikItems changes and removes items. Those that another admin removed meanwhile stay removed.
func (s *Store) SaveMlsnikItems(ctx context.Context, changed []Item, removed []string) error {
	return s.changeMlsnik(ctx, func(tx pgx.Tx) error {
		for _, code := range removed {
			if _, err := tx.Exec(ctx, `DELETE FROM mlsnik_items WHERE id::text = $1`, code); err != nil {
				return err
			}
		}
		for _, it := range changed {
			if _, err := tx.Exec(ctx, `UPDATE mlsnik_items SET name = $2, price = $3 WHERE id::text = $1`, it.Code, it.Name, it.Price); err != nil {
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

type adminMlsnikData struct {
	Rows            []itemRow
	New             itemRow
	Error, NewError string
	Sauna           Money // price per hour, which is here because it needs no page of its own
}

func (a *App) adminMlsnik(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.showMlsnik(w, r, u, adminMlsnikData{})
}

// showMlsnik renders the page, with the stored items unless d already has rows.
func (a *App) showMlsnik(w http.ResponseWriter, r *http.Request, u *User, d adminMlsnikData) error {
	if d.Rows == nil {
		items, err := a.store.MlsnikItems(r.Context())
		if err != nil {
			return err
		}
		for _, it := range items {
			d.Rows = append(d.Rows, itemRow{Code: it.Code, Name: it.Name, Price: it.Price.String()})
		}
	}
	var err error
	if d.Sauna, err = a.store.Price(r.Context(), saunaPrice); err != nil {
		return err
	}
	status := http.StatusOK
	if d.Error != "" || d.NewError != "" {
		status = http.StatusBadRequest
	}
	return a.render(w, r, u, status, "admin_mlsnik", "Úprava Mlsníku", d)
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

func (a *App) adminAddMlsnik(w http.ResponseWriter, r *http.Request, u *User) error {
	d := adminMlsnikData{New: itemRow{Name: r.PostFormValue("name"), Price: r.PostFormValue("price")}}
	it, err := d.New.parse()
	if err == nil {
		err = a.store.AddMlsnikItem(r.Context(), it)
	}
	var ue userError
	if errors.As(err, &ue) {
		d.NewError = ue.Error()
		return a.showMlsnik(w, r, u, d)
	}
	if err != nil {
		return err
	}
	log.Printf("admin %d added %s for %s to Mlsník", u.ID, it.Name, it.Price)
	return a.redirect(w, r, "/admin/mlsnik", "Přidáno: "+it.Name+".")
}

func (a *App) adminSaveMlsnik(w http.ResponseWriter, r *http.Request, u *User) error {
	if err := r.ParseForm(); err != nil {
		return userError("Formulář se nepodařilo přečíst.")
	}
	items, err := a.store.MlsnikItems(r.Context())
	if err != nil {
		return err
	}
	var d adminMlsnikData
	var changed []Item
	var removed []string
	var notes []string
	for _, old := range items {
		if !r.PostForm.Has("name_" + old.Code) {
			// another admin added it after this page was opened
			d.Rows = append(d.Rows, itemRow{Code: old.Code, Name: old.Name, Price: old.Price.String()})
			continue
		}
		row := itemRow{Code: old.Code, Name: r.PostFormValue("name_" + old.Code), Price: r.PostFormValue("price_" + old.Code),
			Remove: r.PostFormValue("remove_"+old.Code) == "yes"}
		d.Rows = append(d.Rows, row)
		if row.Remove {
			removed = append(removed, old.Code)
			notes = append(notes, "removed "+old.Name)
			continue
		}
		it, err := row.parse()
		if err != nil {
			if d.Error == "" {
				d.Error = err.Error()
			}
			continue
		}
		if it != old {
			changed = append(changed, it)
			notes = append(notes, old.Name+" "+old.Price.String()+" -> "+it.Name+" "+it.Price.String())
		}
	}
	if d.Error != "" {
		return a.showMlsnik(w, r, u, d)
	}
	err = a.store.SaveMlsnikItems(r.Context(), changed, removed)
	var ue userError
	if errors.As(err, &ue) {
		d.Error = ue.Error()
		return a.showMlsnik(w, r, u, d)
	}
	if err != nil {
		return err
	}
	if len(notes) == 0 {
		return a.redirect(w, r, "/admin/mlsnik", "Nic se nezměnilo.")
	}
	log.Printf("admin %d changed Mlsník: %s", u.ID, strings.Join(notes, ", "))
	return a.redirect(w, r, "/admin/mlsnik", "Uloženo.")
}
