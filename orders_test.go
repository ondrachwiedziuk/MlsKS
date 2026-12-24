package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestOrders(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	e.addUser("Boss", true)
	p, v, admin := e.loggedIn("Petr"), e.loggedIn("Eva"), e.loggedIn("Boss")
	order := func(b *browser, name string) string {
		t.Helper()
		b.post("/orders", "name", name)
		open, _, err := e.store.Orders(ctx)
		if err != nil || len(open) == 0 || open[len(open)-1].Name != name {
			t.Fatal("not on the list:", name, open, err)
		}
		return fmt.Sprint(open[len(open)-1].ID)
	}
	count := func(open, bought int) {
		t.Helper()
		o, b, err := e.store.Orders(ctx)
		if err != nil || len(o) != open || len(b) != bought {
			t.Errorf("%d open and %d bought, want %d and %d (%v)", len(o), len(b), open, bought, err)
		}
	}

	milk, bread := order(p, "Mléko"), order(p, "Chleba <b>")
	if _, _, page := p.post("/orders", "name", "  "); !strings.Contains(page, `class="flash bad"`) {
		t.Error("an order without a name")
	}
	_, _, page := v.get("/orders")
	if !strings.Contains(page, "Mléko") || !strings.Contains(page, "Petr") || strings.Contains(page, "Chleba <b>") || strings.Contains(page, `form="delete"`) {
		t.Error(page)
	}

	// how much is optional, and it is a part of what the author pays for
	p.post("/orders", "name", "Vejce", "quantity", " 10  kusů ")
	open, _, _ := e.store.Orders(ctx)
	eggs := open[2]
	if eggs.Quantity != "10 kusů" || open[0].Quantity != "" {
		t.Error(open)
	}
	if _, _, page := v.get("/orders"); !strings.Contains(page, "<strong>Vejce</strong><span>10 kusů</span>") {
		t.Error("the quantity is not on the list")
	}
	if _, err := e.store.BuyOrders(ctx, &User{ID: eva, Name: "Eva"}, []Purchase{{eggs.ID, 5000}}); err != nil {
		t.Fatal(err)
	}
	if txs, _ := e.store.Transactions(ctx, petr, 0, 1); txs[0].Name != "Vejce, 10 kusů" {
		t.Error(txs[0].Name)
	}
	v.post("/orders/return", "id", fmt.Sprint(eggs.ID))
	p.post("/orders/delete", "id", fmt.Sprint(eggs.ID))
	e.balance(petr, 0)

	// only the author and admins delete
	v.post("/orders/delete", "id", milk)
	count(2, 0)
	p.post("/orders/delete", "id", order(p, "Omyl"))
	admin.post("/orders/delete", "id", order(p, "Nesmysl"))
	count(2, 0)

	// nothing is saved when any of the things has a problem, and the form keeps what was typed
	for _, bad := range [][]string{{}, {"price_" + milk, "20"}, {"bought_" + milk, "yes"}, {"bought_" + milk, "yes", "price_" + milk, "x"},
		{"bought_" + milk, "yes", "price_" + milk, "-5"}, {"bought_" + milk, "yes", "price_" + milk, "20", "bought_" + bread, "yes"},
		{"bought_999", "yes", "price_999", "5"}} {
		if _, status, page := v.post("/orders/bought", bad...); status != 400 || len(bad) > 3 && bad[1] == "yes" && bad[0] != "bought_999" && !strings.Contains(page, `value="`+bad[3]+`"`) {
			t.Error("accepted, or forgot:", bad, status)
		}
	}
	count(2, 0)
	e.balance(eva, 0)

	_, _, page = v.post("/orders/bought", "bought_"+milk, "yes", "price_"+milk, "20,50", "bought_"+bread, "yes", "price_"+bread, "40")
	if !strings.Contains(page, "připsáno 60,50 Kč") {
		t.Error(page)
	}
	count(0, 2)
	e.balance(eva, 6050)
	e.balance(petr, -6050)
	if _, _, page := p.get("/history"); !strings.Contains(page, "Platí: Eva") || !strings.Contains(page, "Mléko") {
		t.Error(page)
	}
	v.post("/orders/bought", "bought_"+milk, "yes", "price_"+milk, "20,50") // double click
	p.post("/orders/delete", "id", milk)                                    // too late
	p.post("/orders/return", "id", milk)                                    // not the buyer
	count(0, 2)
	e.balance(eva, 6050)

	// a mistake goes back to the list, from the list itself or from the receipt
	v.post("/orders/return", "id", milk)
	count(1, 1)
	e.balance(eva, 4000)
	e.balance(petr, -4000)
	txs, _ := e.store.Transactions(ctx, eva, 0, 1)
	v.post(txPath(txs[0].ID) + "/undo")
	count(2, 0)
	e.balance(eva, 0)
	e.balance(petr, 0)

	// after ten minutes only an admin can do it; corrections of the payment show on the list
	v.post("/orders/bought", "bought_"+milk, "yes", "price_"+milk, "20")
	if _, err := e.store.db.Exec(ctx, `UPDATE orders SET bought_at = bought_at - interval '11 minutes' WHERE bought_by IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	v.post("/orders/return", "id", milk)
	count(1, 1)
	txs, _ = e.store.Transactions(ctx, eva, 0, 1)
	admin.post(fmt.Sprintf("/admin/transactions/%d", txs[0].ID), "name", "Mléko", "created", "2026-01-10T18:00", fmt.Sprintf("share_%d", petr), "25")
	e.balance(eva, 2500)
	if _, bought, _ := e.store.Orders(ctx); bought[0].Price != 2500 {
		t.Error("the list has the old price", bought[0].Price)
	}
	admin.post("/orders/return", "id", milk)
	count(2, 0)
	e.balance(eva, 0)

	// buying for oneself or for free moves no money
	p.post("/orders/bought", "bought_"+milk, "yes")
	v.post("/orders/bought", "bought_"+bread, "yes", "price_"+bread, "0")
	count(0, 2)
	e.balance(petr, 0)
	e.balance(eva, 0)
	v.post("/orders/return", "id", bread)
	count(1, 1)

	// orders of removed people disappear
	if err := e.store.RemoveUser(ctx, petr); err != nil {
		t.Fatal(err)
	}
	count(0, 1)
}

func TestOrderIsBoughtOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	petr := e.addUser("Petr", false)
	var buyers []*User
	for i := range 5 {
		u, err := e.store.User(ctx, e.addUser(fmt.Sprintf("Buyer%d", i), false))
		if err != nil {
			t.Fatal(err)
		}
		buyers = append(buyers, u)
	}
	if err := e.store.AddOrder(ctx, petr, "Mléko", ""); err != nil {
		t.Fatal(err)
	}
	open, _, _ := e.store.Orders(ctx)
	var wg sync.WaitGroup
	for _, b := range buyers {
		wg.Go(func() { e.store.BuyOrders(ctx, b, []Purchase{{open[0].ID, 2000}}) })
	}
	wg.Wait()
	e.balance(petr, -2000)
	var total Money
	for _, b := range buyers {
		u, _ := e.store.User(ctx, b.ID)
		total += u.Balance
	}
	if total != 2000 {
		t.Error("buyers were credited", total)
	}
}
