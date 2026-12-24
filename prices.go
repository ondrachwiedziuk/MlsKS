package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
)

// Prices that admins set in the app. prices.json only provides them for the first start.
const (
	lunchPrice = "lunch"          // the same for all lunches
	saunaPrice = "sauna_per_hour" // for everyone inside together
)

// ImportPrice takes over a price from prices.json, where it has the same name, unless
// there already is one.
func (s *Store) ImportPrice(ctx context.Context, name string, price Money) error {
	if price > 0 {
		_, err := s.db.Exec(ctx, `INSERT INTO prices (name, price) VALUES ($1, $2) ON CONFLICT DO NOTHING`, name, price)
		return err
	}
	_, err := s.Price(ctx, name)
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("prices.json: %s must be set for the first start", name)
	}
	return err
}

func (s *Store) Price(ctx context.Context, name string) (price Money, err error) {
	err = s.db.QueryRow(ctx, `SELECT price FROM prices WHERE name = $1`, name).Scan(&price)
	return
}

func (s *Store) SetPrice(ctx context.Context, name string, price Money) error {
	_, err := s.db.Exec(ctx, `UPDATE prices SET price = $2 WHERE name = $1`, name, price)
	return err
}

// ---- admin pages ----

func (a *App) adminLunchPrice(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.savePrice(w, r, u, lunchPrice, "/admin/lunches",
		"Cena oběda je změněná. Na vytištěném QR kódu zůstala stará, proto ho vytiskni znovu.")
}

func (a *App) adminSaunaPrice(w http.ResponseWriter, r *http.Request, u *User) error {
	return a.savePrice(w, r, u, saunaPrice, "/admin/mlsnik",
		"Cena sauny je změněná. Na vytištěném QR kódu pro vstup zůstala stará, proto ho vytiskni znovu.")
}

func (a *App) savePrice(w http.ResponseWriter, r *http.Request, u *User, name, page, done string) error {
	price, err := ParseMoney(strings.TrimSpace(r.PostFormValue("price")))
	if err != nil {
		return a.redirectBad(w, r, page, capitalize(err.Error())+".")
	}
	if price == 0 {
		return a.redirectBad(w, r, page, "Cena musí být vyšší než nula.")
	}
	old, err := a.store.Price(r.Context(), name)
	if err != nil {
		return err
	}
	if price == old {
		return a.redirect(w, r, page, "Nic se nezměnilo.")
	}
	if err := a.store.SetPrice(r.Context(), name, price); err != nil {
		return err
	}
	log.Printf("admin %d changed the price %s from %s to %s", u.ID, name, old, price)
	return a.redirect(w, r, page, done)
}
