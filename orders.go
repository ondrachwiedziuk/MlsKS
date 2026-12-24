package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Orders are a public shopping list. Whoever buys something pays for it like for a shared
// payment: they get the price credited and the author is charged. Taking that payment back,
// in any way, puts the order on the list again.
type Order struct {
	ID        int64
	UserID    int64
	UserName  string
	Name      string
	Quantity  string // free text, may be empty
	CreatedAt time.Time
	BuyerID   int64 // 0 when nobody has bought it yet
	BuyerName string
	BoughtAt  *time.Time
	Price     Money // 0 also when the buyer wanted nothing
}

const shownBought = 30

// orderRef connects the order with its payment. References from the split form start with a number.
func orderRef(id int64) string { return fmt.Sprintf("order-%d", id) }

func scanOrder(row pgx.CollectableRow) (Order, error) {
	var o Order
	err := row.Scan(&o.ID, &o.UserID, &o.UserName, &o.Name, &o.Quantity, &o.CreatedAt, &o.BuyerID, &o.BuyerName, &o.BoughtAt, &o.Price)
	return o, err
}

// Orders returns what to buy, oldest first, and what was bought recently, latest first.
func (s *Store) Orders(ctx context.Context) (open, bought []Order, err error) {
	const query = `SELECT o.id, o.user_id, u.name, o.name, o.quantity, o.created_at, coalesce(o.bought_by, 0), coalesce(b.name, ''), o.bought_at, o.price
		FROM orders o JOIN users u ON u.id = o.user_id LEFT JOIN users b ON b.id = o.bought_by `
	rows, _ := s.db.Query(ctx, query+`WHERE o.bought_by IS NULL AND u.removed_at IS NULL ORDER BY o.id`)
	if open, err = pgx.CollectRows(rows, scanOrder); err != nil {
		return
	}
	rows, _ = s.db.Query(ctx, query+`WHERE o.bought_by IS NOT NULL ORDER BY o.bought_at DESC, o.id DESC LIMIT $1`, shownBought)
	bought, err = pgx.CollectRows(rows, scanOrder)
	return
}

func (s *Store) AddOrder(ctx context.Context, userID int64, name, quantity string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO orders (user_id, name, quantity) VALUES ($1, $2, $3)`, userID, name, quantity)
	return err
}

// DeleteOrder removes an order that nobody has bought. Only admins may delete orders of others.
func (s *Store) DeleteOrder(ctx context.Context, u *User, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM orders WHERE id = $1 AND bought_by IS NULL AND (user_id = $2 OR $3)`, id, u.ID, u.IsAdmin)
	if err == nil && tag.RowsAffected() == 0 {
		return errNotFound
	}
	return err
}

// Purchase is an ordered thing as bought.
type Purchase struct {
	OrderID int64
	Price   Money
}

// BuyOrders marks everything as bought and moves the money, or does nothing if there is a problem.
// It returns how much the buyer was credited.
func (s *Store) BuyOrders(ctx context.Context, buyer *User, purchases []Purchase) (credited Money, err error) {
	var ids []int64
	for _, p := range purchases {
		ids = append(ids, p.OrderID)
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		type order struct {
			ID, UserID int64
			Name, User string
			Open       bool
		}
		rows, _ := tx.Query(ctx, `SELECT o.id, o.user_id, concat_ws(', ', o.name, nullif(o.quantity, '')), u.name, o.bought_by IS NULL FROM orders o JOIN users u ON u.id = o.user_id
			WHERE o.id = ANY($1) ORDER BY o.id FOR UPDATE OF o`, ids)
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[order])
		if err != nil {
			return err
		}
		orders := map[int64]order{}
		users := []int64{buyer.ID}
		for _, o := range found {
			if !o.Open {
				return userError("„" + o.Name + "“ už mezitím někdo koupil.")
			}
			orders[o.ID] = o
			users = append(users, o.UserID)
		}
		if _, err := lockUsers(ctx, tx, users); err != nil {
			return err
		}
		for _, p := range purchases {
			o, ok := orders[p.OrderID]
			if !ok {
				return userError("Některou z objednávek mezitím někdo smazal.")
			}
			if _, err := tx.Exec(ctx, `UPDATE orders SET bought_by = $2, bought_at = now(), price = $3 WHERE id = $1`, o.ID, buyer.ID, p.Price); err != nil {
				return err
			}
			if p.Price == 0 || o.UserID == buyer.ID {
				continue // nobody owes anything
			}
			if _, err := addShared(ctx, tx, buyer, orderRef(o.ID), o.Name, "Nákup pro: "+o.User, []Share{{o.UserID, p.Price}}); err != nil {
				return err
			}
			credited += p.Price
		}
		return nil
	})
	return
}

// ReturnOrder takes back a purchase. The buyer can do it for a while, an admin always.
func (s *Store) ReturnOrder(ctx context.Context, u *User, id int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT TRUE FROM orders WHERE id = $1 AND bought_by IS NOT NULL
			AND (bought_by = $2 AND bought_at > now() - $3::interval OR $4) FOR UPDATE`, id, u.ID, undoWindow, u.IsAdmin).Scan(&ok)
		if err != nil {
			return err
		}
		return removeShared(ctx, tx, orderRef(id))
	})
}

// ---- pages ----

type orderRow struct {
	Order
	Mine      bool
	CanDelete bool
	CanReturn bool
	Ticked    bool
	Typed     string // the price
}

type ordersData struct {
	Error  string
	Open   []orderRow
	Bought []orderRow
}

func (a *App) orders(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.showOrders(w, r, u, "")
}

// showOrders renders the list. After a problem it keeps what was ticked and typed.
func (a *App) showOrders(w http.ResponseWriter, r *http.Request, u *User, problem string) error {
	open, bought, err := a.store.Orders(r.Context())
	if err != nil {
		return err
	}
	d := ordersData{Error: problem}
	for _, o := range open {
		id := strconv.FormatInt(o.ID, 10)
		mine := o.UserID == u.ID
		d.Open = append(d.Open, orderRow{Order: o, Mine: mine, CanDelete: mine || u.IsAdmin,
			Ticked: r.PostFormValue("bought_"+id) == "yes", Typed: r.PostFormValue("price_" + id)})
	}
	for _, o := range bought {
		recent := o.BuyerID == u.ID && time.Since(*o.BoughtAt) < undoWindow
		d.Bought = append(d.Bought, orderRow{Order: o, Mine: o.UserID == u.ID, CanReturn: recent || u.IsAdmin})
	}
	status := http.StatusOK
	if problem != "" {
		status = http.StatusBadRequest
	}
	return a.render(w, r, u, status, "orders", "Nákup", d)
}

func (a *App) orderAdd(w http.ResponseWriter, r *http.Request, u *User) error {
	name, err := formText(r, "name", "Co koupit", true)
	if err != nil {
		return a.problem(w, r, "/orders", err)
	}
	quantity, err := formText(r, "quantity", "Množství", false)
	if err != nil {
		return a.problem(w, r, "/orders", err)
	}
	if err := a.store.AddOrder(r.Context(), u.ID, name, quantity); err != nil {
		return err
	}
	return a.redirect(w, r, "/orders", "Přidáno na seznam: "+name+".")
}

func (a *App) orderDelete(w http.ResponseWriter, r *http.Request, u *User) error {
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	err := a.store.DeleteOrder(r.Context(), u, id)
	if errors.Is(err, errNotFound) {
		return a.redirectBad(w, r, "/orders", "Tuhle objednávku smazat nejde. Možná už ji někdo koupil.")
	}
	if err != nil {
		return err
	}
	return a.redirect(w, r, "/orders", "Objednávka je smazaná.")
}

func (a *App) orderReturn(w http.ResponseWriter, r *http.Request, u *User) error {
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	err := a.store.ReturnOrder(r.Context(), u, id)
	if errors.Is(err, errNotFound) {
		return a.redirectBad(w, r, "/orders", "Tohle už nejde vrátit. Požádej o opravu správce.")
	}
	if err != nil {
		return err
	}
	if u.IsAdmin {
		log.Printf("user %d took back the purchase of order %d", u.ID, id)
	}
	return a.redirect(w, r, "/orders", "Vráceno zpět na seznam.")
}

// ordersBought saves everything that was ticked.
func (a *App) ordersBought(w http.ResponseWriter, r *http.Request, u *User) error {
	if err := r.ParseForm(); err != nil {
		return userError("Formulář se nepodařilo přečíst.")
	}
	open, _, err := a.store.Orders(r.Context())
	if err != nil {
		return err
	}
	names := map[string]Order{}
	for _, o := range open {
		names[strconv.FormatInt(o.ID, 10)] = o
	}
	var purchases []Purchase
	for key := range r.PostForm {
		id, ok := strings.CutPrefix(key, "bought_")
		if !ok || r.PostForm.Get(key) != "yes" {
			continue
		}
		o, ok := names[id]
		if !ok {
			return a.showOrders(w, r, u, "Některou z vybraných věcí mezitím někdo koupil nebo smazal. Zkontroluj seznam a ulož ho znovu.")
		}
		typed := strings.TrimSpace(r.PostForm.Get("price_" + id))
		if typed == "" && o.UserID == u.ID {
			typed = "0" // nobody pays themselves
		}
		if typed == "" {
			return a.showOrders(w, r, u, o.Name+": vyplň cenu. Pokud za to nic nechceš, napiš 0.")
		}
		price, err := ParseMoney(typed)
		if err != nil {
			return a.showOrders(w, r, u, o.Name+": "+err.Error()+".")
		}
		purchases = append(purchases, Purchase{o.ID, price})
	}
	if len(purchases) == 0 {
		return a.showOrders(w, r, u, "Zaškrtni, co máš koupené.")
	}
	credited, err := a.store.BuyOrders(r.Context(), u, purchases)
	var ue userError
	if errors.As(err, &ue) {
		return a.showOrders(w, r, u, ue.Error())
	}
	if errors.Is(err, errGone) {
		return a.showOrders(w, r, u, capitalize(err.Error())+".")
	}
	if err != nil {
		return err
	}
	message := "Uloženo."
	if credited > 0 {
		message = fmt.Sprintf("Uloženo. Za nákup máš připsáno %s %s.", credited, a.catalog.Get().Currency)
	}
	return a.redirect(w, r, "/orders", message)
}
