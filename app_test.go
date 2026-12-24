package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

func TestMain(m *testing.M) {
	bcryptCost = bcrypt.MinCost
	os.Exit(m.Run())
}

func TestMoney(t *testing.T) {
	for in, want := range map[string]Money{"15": 1500, "12,5": 1250, "12.05": 1205, "1 234": 123400, "0": 0} {
		if got, err := ParseMoney(in); err != nil || got != want {
			t.Errorf("ParseMoney(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "-5", "+5", "1.234", "5,", "abc", "1e3", "1,2,3", "9999999999", "1000001"} {
		if got, err := ParseMoney(in); err == nil {
			t.Errorf("ParseMoney(%q) = %d, want an error", in, got)
		}
	}
	for in, want := range map[Money]string{0: "0", -1500: "−15", 123456789: "1\u00a0234\u00a0567,89", -5: "−0,05"} {
		if got := in.String(); got != want {
			t.Errorf("%d = %q, want %q", int64(in), got, want)
		}
	}
	if got := fmt.Sprint(splitEqually(10000, 3)); got != "[33,34 33,33 33,33]" {
		t.Error(got)
	}
}

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/qr/bezinka/03": "/qr/bezinka/03", "/buy/mlsnik?item=a": "/buy/mlsnik?item=a",
		"": "/", "//evil.example": "/", "https://evil.example/": "/", `/\evil.example`: "/", "/\t/evil.example": "/",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q", in, got)
		}
	}
}

func TestDeadline(t *testing.T) {
	d, err := parseDeadline("2027-01-11")
	if err != nil || d.Format("2006-01-02 15:04") != "2027-01-11 23:59" {
		t.Error(d, err)
	}
	if _, err := parseDeadline("11. 1. 2027"); err == nil {
		t.Error("accepted a wrong format")
	}
}

// ---- tests against a real database and the whole HTTP stack ----

type env struct {
	t     *testing.T
	store *Store
	app   *App
	srv   *httptest.Server
	dir   string
}

func newEnv(t *testing.T) *env {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	t.Parallel()
	ctx := context.Background()
	db, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := "test_" + strings.ToLower(rand.Text())
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Exec(ctx, "DROP SCHEMA "+name+" CASCADE")
		db.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", name)
	q.Set("pool_max_conns", "6") // the tests run in parallel and share the server's 100 connections
	u.RawQuery = q.Encode()
	store, err := openStore(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.db.Close)

	e := &env{t: t, store: store, dir: t.TempDir()}
	e.write("prices.json", `{"mlsnik":[{"name":"Tatranka","price":15}],"bezinka":[{"code":"03","name":"Bezinka 0,3 L","price":12}],"sauna_per_hour":60,"lunch":90}`)
	e.write("lunches.json", `[{"id":"open","name":"Soup","cook":"Eva","book_until":"2999-01-01"},{"id":"closed","name":"Old soup","cook":"Eva","book_until":"2000-01-01"}]`)
	catalog, err := openCatalog(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ImportItems(ctx, "mlsnik", catalog.Get().Mlsnik); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportItems(ctx, "bezinka", catalog.Get().Bezinka); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportLunches(ctx, e.dir); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportPrice(ctx, lunchPrice, catalog.Get().LunchPrice); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportPrice(ctx, saunaPrice, catalog.Get().SaunaPerHour); err != nil {
		t.Fatal(err)
	}
	app, err := newApp(store, catalog, &Mailer{}, "http://mlsks.test", e.dir)
	if err != nil {
		t.Fatal(err)
	}
	e.app = app
	e.srv = httptest.NewServer(app.routes())
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) write(name, content string) {
	if err := os.WriteFile(e.dir+"/"+name, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

const testPassword = "correct horse"

func (e *env) addUser(name string, admin bool) int64 {
	e.t.Helper()
	id, err := e.store.CreateUser(context.Background(), name, strings.ToLower(name)+"@example.org", testPassword, admin)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) balance(id int64, want Money) {
	e.t.Helper()
	var balance, sum Money
	err := e.store.db.QueryRow(context.Background(), `SELECT balance,
		(SELECT coalesce(sum(amount), 0)::bigint FROM transactions WHERE user_id = users.id) FROM users WHERE id = $1`, id).Scan(&balance, &sum)
	if err != nil {
		e.t.Fatal(err)
	}
	if balance != want || sum != want {
		e.t.Errorf("user %d: balance %s, sum of transactions %s, want %s", id, balance, sum, want)
	}
}

type browser struct {
	e *env
	c *http.Client
}

func (e *env) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{e, &http.Client{Jar: jar}}
}

func (e *env) loggedIn(name string) *browser {
	e.t.Helper()
	b := e.browser()
	path, _, body := b.post("/login", "email", strings.ToLower(name)+"@example.org", "password", testPassword)
	if path != "/" {
		e.t.Fatalf("login of %s ended at %s: %s", name, path, body)
	}
	return b
}

// do returns the final path after redirects, the status and the page.
func (b *browser) do(req *http.Request) (string, int, string) {
	b.e.t.Helper()
	res, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.Request.URL.Path, res.StatusCode, string(body)
}

func (b *browser) get(path string, header ...string) (string, int, string) {
	b.e.t.Helper()
	req, _ := http.NewRequest("GET", b.e.srv.URL+path, nil)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return b.do(req)
}

func (b *browser) post(path string, form ...string) (string, int, string) {
	b.e.t.Helper()
	v := url.Values{}
	for i := 0; i < len(form); i += 2 {
		v.Add(form[i], form[i+1])
	}
	req, _ := http.NewRequest("POST", b.e.srv.URL+path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

func TestScanWithoutLoginBuysAfterLogin(t *testing.T) {
	e := newEnv(t)
	id := e.addUser("Petr", false)
	b := e.browser()
	path, _, page := b.get("/qr/bezinka/03")
	if path != "/login" || !strings.Contains(page, `value="/qr/bezinka/03"`) {
		t.Fatalf("got %s: %s", path, page)
	}
	e.balance(id, 0)
	path, _, page = b.post("/login", "email", "PETR@example.org", "password", testPassword, "next", "/qr/bezinka/03")
	if !strings.HasPrefix(path, "/tx/") || !strings.Contains(page, "Bezinka 0,3 L") {
		t.Fatalf("got %s", path)
	}
	e.balance(id, -1200)
	b.get(path) // reloading the receipt buys nothing
	e.balance(id, -1200)
	b.post(path + "/undo")
	e.balance(id, 0)
}

func TestScanGuards(t *testing.T) {
	e := newEnv(t)
	id := e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	b.get("/qr/bezinka/03", "Sec-Purpose", "prefetch")
	if path, _, _ := b.get("/qr/bezinka/03", "Sec-Fetch-Site", "cross-site"); path != "/buy/bezinka" {
		t.Error("a link from another site ended at", path)
	}
	req, _ := http.NewRequest("HEAD", e.srv.URL+"/qr/bezinka/03", nil)
	b.do(req)
	if _, status, _ := b.get("/qr/bezinka/99"); status != 400 {
		t.Error("unknown drink:", status)
	}
	e.balance(id, 0)
	b.get("/qr/lunch")
	e.balance(id, -9000)

	req, _ = http.NewRequest("POST", e.srv.URL+"/buy/mlsnik", strings.NewReader("item=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if _, status, _ := b.do(req); status != 403 {
		t.Error("cross-site POST:", status)
	}
	e.balance(id, -9000)
}

func TestCurrencyReload(t *testing.T) {
	e := newEnv(t)
	e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	shows := func(price string) {
		t.Helper()
		if _, _, page := b.get("/mlsnik"); !strings.Contains(page, price) {
			t.Errorf("no %q in %s", price, page)
		}
	}
	shows("12\u00a0Kč")
	e.write("prices.json", `{"currency":"Eur","bezinka":[{"code":"03","name":"Bezinka","price":99}]}`)
	shows("12\u00a0Eur") // the prices are in the database
	e.write("prices.json", `{broken`)
	shows("12\u00a0Eur")
}

func TestDrinks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.addUser("Petr", false)
	e.addUser("Boss", true)
	user, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	for _, path := range []string{drinksAction, drinksAction + "/new"} {
		if _, status, _ := user.post(path, "name", "Zdarma", "price", "1", "name_03", "Bezinka", "price_03", "1"); status != 404 {
			t.Error("a user edited drinks:", status)
		}
	}
	if _, _, page := admin.post(drinksAction+"/new", "name", "Kofola 0,5 L", "price", "25"); !strings.Contains(page, "Přidáno: Kofola 0,5 L") {
		t.Error(page)
	}
	drinks, err := e.store.Items(ctx, "bezinka")
	if err != nil || len(drinks) != 2 || drinks[0].Code != "03" || drinks[1].Name != "Kofola 0,5 L" {
		t.Fatal(drinks, err)
	}
	kofola := "/qr/bezinka/" + drinks[1].Code
	if _, _, page := admin.get("/admin/qr"); !strings.Contains(page, "http://mlsks.test"+kofola) || !strings.Contains(page, "25 Kč") {
		t.Error("no QR code for the new drink")
	}
	if _, _, page := user.get("/mlsnik"); !strings.Contains(page, "Kofola 0,5 L") {
		t.Error("the new drink is not on offer")
	}
	user.get(kofola)
	e.balance(id, -2500)

	// the order is that of adding, also with ten and more items
	for i := range 12 {
		if err := e.store.AddItem(ctx, "mlsnik", Item{Name: fmt.Sprint("Věc ", i), Price: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if items, _ := e.store.Items(ctx, "mlsnik"); len(items) != 13 || items[0].Name != "Tatranka" || items[1].Name != "Věc 0" || items[12].Name != "Věc 11" {
		t.Error("wrong order:", items)
	}

	// an edit keeps the printed codes working, with the new price
	if _, _, page := admin.post(drinksAction, "name_03", "Bezinka malá", "price_03", "13"); !strings.Contains(page, "vytiskni znovu") {
		t.Error(page)
	}
	user.get("/qr/bezinka/03")
	e.balance(id, -3800)
	if _, status, page := admin.post(drinksAction, "name_03", "Kofola 0,5 L", "price_03", "77"); status != 400 || !strings.Contains(page, `value="77"`) || !strings.Contains(page, `value="Tatranka"`) {
		t.Error("two drinks with one name, or a list got lost:", status)
	}
	// Mlsník may have an item with the same name, and the forms do not mix the lists
	admin.post("/admin/mlsnik/new", "name", "Bezinka malá", "price", "5")
	admin.post("/admin/mlsnik", "name_03", "X", "price_03", "1", "remove_03", "yes")
	if drinks, _ := e.store.Items(ctx, "bezinka"); len(drinks) != 2 || drinks[0].Price != 1300 {
		t.Error(drinks)
	}

	admin.post(drinksAction, "name_03", "", "remove_03", "yes")
	if _, status, page := user.get("/qr/bezinka/03"); status != 400 || !strings.Contains(page, "už není v nabídce") {
		t.Error("bought a removed drink:", status)
	}
	e.balance(id, -3800)
	if err := e.store.ImportItems(ctx, "bezinka", []Item{{Code: "03", Name: "Zpátky", Price: 100}}); err != nil {
		t.Error(err)
	}
	if drinks, _ := e.store.Items(ctx, "bezinka"); len(drinks) != 1 {
		t.Error("imported again", drinks)
	}
}

func TestMlsnik(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.addUser("Petr", false)
	e.addUser("Boss", true)
	user, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	code := func(name string) string {
		t.Helper()
		items, err := e.store.Items(ctx, "mlsnik")
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.Name == name {
				return it.Code
			}
		}
		return ""
	}
	tatranka := code("Tatranka")
	if _, _, page := user.get("/buy/mlsnik?item=" + tatranka); !strings.Contains(page, "15\u00a0Kč") {
		t.Error(page)
	}
	e.balance(id, 0)
	user.post("/buy/mlsnik", "item", tatranka, "price", "1500")
	e.balance(id, -1500)

	for _, path := range []string{"/admin/mlsnik", "/admin/mlsnik/new"} {
		if _, status, _ := user.post(path, "name", "Zdarma", "price", "1", "name_"+tatranka, "Tatranka", "price_"+tatranka, "1"); status != 404 {
			t.Error("a user edited Mlsník:", status)
		}
	}
	if _, _, page := admin.post("/admin/mlsnik/new", "name", " Horalka ", "price", "16,50"); !strings.Contains(page, "Přidáno: Horalka") {
		t.Error(page)
	}
	horalka := code("Horalka")
	for _, bad := range [][]string{{"name", "", "price", "5"}, {"name", "X", "price", "0"}, {"name", "X", "price", "-5"}, {"name", "TATRANKA", "price", "5"}} {
		if _, status, page := admin.post("/admin/mlsnik/new", bad...); status != 400 || !strings.Contains(page, `value="`+bad[1]+`"`) {
			t.Error("accepted, or forgot what was typed:", bad, status)
		}
	}

	// the names may be swapped in one go; an item missing in the form stays as it is
	admin.post("/admin/mlsnik/new", "name", "Kofila", "price", "20")
	admin.post("/admin/mlsnik", "name_"+tatranka, "Horalka", "price_"+tatranka, "18", "name_"+horalka, "Tatranka", "price_"+horalka, "16,50")
	if code("Horalka") != tatranka || code("Tatranka") != horalka || code("Kofila") == "" {
		t.Error("the names were not swapped")
	}
	if _, status, _ := admin.post("/admin/mlsnik", "name_"+tatranka, "Tatranka", "price_"+tatranka, "18", "name_"+horalka, "Tatranka", "price_"+horalka, "1"); status != 400 {
		t.Error("two items with one name:", status)
	}
	if path, _, page := user.post("/buy/mlsnik", "item", tatranka, "price", "1500"); path != "/buy/mlsnik" || !strings.Contains(page, "Cena se mezitím změnila") {
		t.Error("charged a price that was not confirmed")
	}
	e.balance(id, -1500)

	// removing does not touch past purchases, and prices.json does not bring anything back
	admin.post("/admin/mlsnik", "name_"+tatranka, "", "price_"+tatranka, "", "remove_"+tatranka, "yes")
	if _, status, _ := user.post("/buy/mlsnik", "item", tatranka, "price", "1800"); status != 400 {
		t.Error("bought a removed item:", status)
	}
	e.balance(id, -1500)
	if err := e.store.ImportItems(ctx, "mlsnik", []Item{{Name: "Zpátky", Price: 100}}); err != nil || code("Zpátky") != "" {
		t.Error("imported again", err)
	}
	if _, status, _ := user.get("/buy/mlsnik?item=x"); status != 404 {
		t.Error(status)
	}
}

func TestArrivalAndDeparture(t *testing.T) {
	e := newEnv(t)
	id := e.addUser("Petr", false)
	e.addUser("Boss", true)
	b, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	check := func(here bool, records int) {
		t.Helper()
		u, err := e.store.User(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		txs, _ := e.store.Transactions(context.Background(), id, 0, 10)
		if u.Here() != here || len(txs) != records {
			t.Errorf("here %v with %d records, want %v with %d", u.Here(), len(txs), here, records)
		}
	}
	b.get("/qr/depart") // never arrived
	check(false, 0)
	if path, _, page := b.get("/qr/arrive"); path != "/" || !strings.Contains(page, "Vítej") || !strings.Contains(page, "Odjíždím") {
		t.Error(path, page)
	}
	b.get("/qr/arrive") // scanned twice
	check(true, 1)
	if _, _, page := admin.get("/admin"); !strings.Contains(page, "Právě tady: 1 z 2") {
		t.Error(page)
	}
	if path, _, _ := b.get("/qr/depart", "Sec-Fetch-Site", "cross-site"); path != "/" {
		t.Error(path)
	}
	check(true, 1)
	b.post("/depart")
	b.get("/qr/depart")
	check(false, 2)
	b.post("/arrive") // came back
	check(true, 3)
	b.post("/account", "name", "Petr", "email", "petr@example.org", "arrival", "2999-01-01T10:00")
	if u, _ := e.store.User(context.Background(), id); u.Arrival.Year() > 2900 {
		t.Error("accepted an arrival in the future")
	}
	e.balance(id, 0)
}

func TestLunch(t *testing.T) {
	e := newEnv(t)
	id := e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	b.post("/lunch/book", "id", "open")
	b.post("/lunch/book", "id", "open")
	if _, status, _ := b.post("/lunch/book", "id", "closed"); status != 400 {
		t.Error("booked after the deadline:", status)
	}
	_, _, page := b.get("/lunch")
	if !strings.Contains(page, "1 přihlášený") || !strings.Contains(page, "<li>Petr</li>") {
		t.Error(page)
	}
	e.balance(id, 0)
	b.post("/lunch/cancel", "id", "open")
	if m, _ := e.store.Bookings(context.Background()); len(m) != 0 {
		t.Error(m)
	}
}

func TestAdminLunches(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.addUser("Petr", false)
	e.addUser("Boss", true)
	user, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	user.post("/lunch/book", "id", "open")
	user.get("/qr/lunch")
	e.balance(id, -9000)

	for _, path := range []string{"/admin/lunches", "/admin/lunches/new"} {
		if _, status, _ := user.post(path, "name", "X", "until", "2999-01-01T10:00", "name_open", "X", "until_open", "2999-01-01T10:00"); status != 404 {
			t.Error("a user edited lunches:", status)
		}
	}
	if _, _, page := admin.get("/admin/lunches"); !strings.Contains(page, "i s přihláškami (1)") || !strings.Contains(page, `value="2999-01-01T23:59"`) {
		t.Error(page)
	}

	// an edit keeps the booking, and what the form did not contain
	if _, _, page := admin.post("/admin/lunches", "name_open", "Svíčková", "cook_open", "Jan", "day_open", "2999-01-03", "until_open", "2999-01-02T18:00"); !strings.Contains(page, "Uloženo") {
		t.Error(page)
	}
	_, _, page := user.get("/lunch")
	for _, want := range []string{"Svíčková", "Vaří: Jan", "čtvrtek 3. 1. 2999", "2. 1. 2999 18:00", "Jdeš na oběd", "Old soup"} {
		if !strings.Contains(page, want) {
			t.Error("no", want)
		}
	}
	if _, _, page := user.get("/history"); !strings.Contains(page, "Svíčková · čtvrtek 3. 1. 2999") {
		t.Error("the booking has the old name")
	}
	for _, bad := range [][]string{
		{"name_open", "", "day_open", "2999-01-03", "until_open", "2999-01-02T18:00"}, {"name_open", "X", "day_open", "2999-01-03", "until_open", ""},
		{"name_open", "X", "day_open", "", "until_open", "2999-01-02T18:00"}, {"name_open", "X", "day_open", "2999-01-01", "until_open", "2999-01-02T18:00"},
		{"name_open", "Old soup", "day_open", "2999-01-03", "until_open", "2999-01-02T18:00", "name_closed", "Old soup", "day_closed", "2999-01-03", "until_closed", "2999-01-02T18:00"},
	} {
		if _, status, _ := admin.post("/admin/lunches", bad...); status != 400 {
			t.Error("accepted", bad)
		}
	}

	add := []string{"name", "Guláš", "cook", "", "day", "2999-01-04", "until", "2999-01-03T18:00"}
	admin.post("/admin/lunches/new", add...)
	if _, status, _ := admin.post("/admin/lunches/new", add...); status != 400 {
		t.Error("added twice:", status)
	}
	if _, status, page := admin.post("/admin/lunches/new", "name", "Pozdě", "day", "2020-01-04", "until", "2020-01-03T18:00"); status != 400 || !strings.Contains(page, `value="Pozdě"`) {
		t.Error("added a lunch that is over:", status)
	}
	if _, status, _ := admin.post("/admin/lunches/new", "name", "Bez data", "until", "2999-01-03T18:00"); status != 400 {
		t.Error("added a lunch without a date:", status)
	}
	lunches, err := e.store.Lunches(ctx)
	if err != nil || len(lunches) != 3 || lunches[1].Name != "Guláš" || lunches[2].Name != "Old soup" {
		t.Fatal(lunches, err)
	}
	user.post("/lunch/book", "id", lunches[1].ID)

	admin.post("/admin/lunches", "name_open", "", "remove_open", "yes")
	bookings, _ := e.store.Bookings(ctx)
	if len(bookings) != 1 || len(bookings[lunches[1].ID]) != 1 {
		t.Error("wrong bookings after the removal:", bookings)
	}
	if _, status, _ := user.post("/lunch/book", "id", "open"); status != 400 {
		t.Error("booked a removed lunch:", status)
	}
	e.balance(id, -9000) // the lunch that was eaten stays paid
	if err := e.store.ImportLunches(ctx, e.dir); err != nil {
		t.Error(err)
	}
	if lunches, _ := e.store.Lunches(ctx); len(lunches) != 2 {
		t.Error("imported again")
	}
}

func TestLunchPrice(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.addUser("Petr", false)
	e.addUser("Boss", true)
	user, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	user.get("/qr/lunch")
	e.balance(id, -9000)
	if _, status, _ := user.post("/admin/mlsnik/lunch", "price", "1"); status != 404 {
		t.Error("a user changed the price:", status)
	}
	for _, bad := range []string{"", "0", "-5", "abc"} {
		if _, _, page := admin.post("/admin/mlsnik/lunch", "price", bad); !strings.Contains(page, `class="flash bad"`) {
			t.Error("accepted", bad)
		}
	}
	if _, _, page := admin.post("/admin/mlsnik/lunch", "price", "95,50"); !strings.Contains(page, `value="95,50"`) {
		t.Error(page)
	}
	e.balance(id, -9000) // what was paid stays
	for _, path := range []string{"/lunch", "/buy/lunch"} {
		if _, _, page := user.get(path); !strings.Contains(page, "95,50\u00a0Kč") {
			t.Error(path, "shows another price")
		}
	}
	if _, _, page := admin.get("/admin/qr"); !strings.Contains(page, "95,50 Kč") {
		t.Error("the QR code has another price")
	}
	if path, _, _ := user.post("/buy/lunch", "price", "9000"); path != "/buy/lunch" {
		t.Error("charged a price that was not confirmed")
	}
	e.balance(id, -9000)
	user.get("/qr/lunch")
	e.balance(id, -18550)
	// a restart does not bring back the price from the file
	if err := e.store.ImportPrice(ctx, lunchPrice, 9000); err != nil {
		t.Error(err)
	}
	if p, _ := e.store.Price(ctx, lunchPrice); p != 9550 {
		t.Error(p)
	}
}

func TestLoadLunches(t *testing.T) {
	dir := t.TempDir()
	if l, err := loadLunches(dir); err != nil || len(l) != 0 {
		t.Error("a missing file:", l, err)
	}
	for content, ok := range map[string]bool{
		`[{"name":"A","book_until":"2027-01-11"}]`: true, `[]`: true, `[{"name":"A","date":"2027-01-12","book_until":"2027-01-11"}]`: true,
		`[{"name":"A","date":"12. 1.","book_until":"2027-01-11"}]`: false,
		`[{"name":"","book_until":"2027-01-11"}]`:                  false, `[{"name":"A","book_until":"11. 1."}]`: false, `[{`: false,
		`[{"name":"A","book_until":"2027-01-11"},{"name":"A","book_until":"2027-01-11"}]`: false,
	} {
		os.WriteFile(dir+"/lunches.json", []byte(content), 0o600)
		if _, err := loadLunches(dir); (err == nil) != ok {
			t.Errorf("%s: %v", content, err)
		}
	}
	os.WriteFile(dir+"/lunches.json", []byte(`[{"name":"A","book_until":"2027-01-11"}]`), 0o600)
	if l, _ := loadLunches(dir); l[0].ID != "A 2027-01-11" {
		t.Error("existing bookings would be lost:", l[0].ID)
	}
}

func TestSplit(t *testing.T) {
	e := newEnv(t)
	petr, eva, jan := e.addUser("Petr", false), e.addUser("Eva", false), e.addUser("Jan", false)
	id := func(n int64) string { return fmt.Sprint(n) }
	b := e.loggedIn("Petr")
	form := []string{"ref", "abc", "amount", "100", "name", "Pizza", "person", id(petr), "person", id(eva), "person", id(jan)}
	_, _, page := b.post("/split", append(form, "action", "equal")...)
	if strings.Count(page, `value="33,33"`) != 2 || strings.Count(page, `value="33,34"`) != 1 {
		t.Error(page)
	}
	shares := func(p, e, j string) []string {
		return append(form[:len(form):len(form)], "action", "save", "share_"+id(petr), p, "share_"+id(eva), e, "share_"+id(jan), j)
	}
	for _, bad := range [][]string{shares("10", "10", "10"), shares("50", "50", "50"), shares("x", "50", "50"), shares("200", "-100", "0")} {
		if _, status, _ := b.post("/split", bad...); status != 400 {
			t.Error("accepted", bad)
		}
	}
	e.balance(petr, 0)
	path, _, _ := b.post("/split", shares("20", "50,5", "29,5")...)
	b.post("/split", shares("20", "50,5", "29,5")...) // double click
	e.balance(petr, 8000)
	e.balance(eva, -5050)
	e.balance(jan, -2950)

	other := e.loggedIn("Eva")
	if _, status, _ := other.post(path + "/undo"); status != 400 {
		t.Error("someone else undid the payment:", status)
	}
	b.post(path + "/undo")
	for _, u := range []int64{petr, eva, jan} {
		e.balance(u, 0)
	}
}

func TestBalanceUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	ctx := context.Background()
	p, _ := e.store.User(ctx, petr)
	v, _ := e.store.User(ctx, eva)
	var wg sync.WaitGroup
	for i := range 40 {
		payer, other := p, v
		if i%2 == 1 {
			payer, other = v, p
		}
		wg.Go(func() {
			if _, err := e.store.AddShared(ctx, payer, fmt.Sprint(i), "x", "", []Share{{other.ID, 100}, {payer.ID, 100}}); err != nil {
				t.Error(err)
			}
			if _, err := e.store.AddTransaction(ctx, Transaction{UserID: petr, Kind: "mlsnik", Name: "x", Amount: -100}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	e.balance(petr, -4000)
	e.balance(eva, 0)
}

func TestAdmin(t *testing.T) {
	e := newEnv(t)
	boss, petr := e.addUser("Boss", true), e.addUser("Petr", false)
	user, admin := e.loggedIn("Petr"), e.loggedIn("Boss")
	page := fmt.Sprintf("/admin/users/%d", petr)

	for _, path := range []string{"/admin", "/admin/mlsnik", "/admin/lunches", "/admin/transactions", "/admin/qr", "/admin/users/new", page} {
		if _, status, _ := user.get(path); status != 404 {
			t.Errorf("a user opened %s: %d", path, status)
		}
		if _, status, _ := admin.get(path); status != 200 {
			t.Errorf("admin %s: %d", path, status)
		}
	}
	// people cannot promote themselves
	user.post("/account", "name", "Petr", "email", "petr@example.org", "admin", "yes")
	if u, _ := e.store.User(context.Background(), petr); u.IsAdmin {
		t.Fatal("a user became admin")
	}

	path, _, _ := admin.post("/admin/users/new", "name", "Nová", "email", "nova@example.org", "password", "long enough")
	if !regexp.MustCompile(`^/admin/users/\d+$`).MatchString(path) {
		t.Error(path)
	}
	if _, status, body := admin.post("/admin/users/new", "name", "Nová", "email", "NOVA@example.org", "password", "long enough"); status != 400 || !strings.Contains(body, "Tento e-mail už používá jiný účet") {
		t.Error("duplicate email:", status)
	}
	admin.post(page+"/transaction", "direction", "credit", "amount", "500")
	admin.post(page+"/transaction", "direction", "charge", "amount", "120,50", "name", "Broken glass")
	e.balance(petr, 37950)

	// a new password logs the user out
	admin.post(page+"/password", "password", "another one")
	if path, _, _ := user.get("/"); path != "/login" {
		t.Error("still logged in after a password reset")
	}

	// the last admin has to stay
	self := fmt.Sprintf("/admin/users/%d", boss)
	admin.post(self+"/remove", "sure", "yes")
	admin.post(self, "name", "Boss", "email", "boss@example.org")
	if u, err := e.store.User(context.Background(), boss); err != nil || !u.IsAdmin {
		t.Fatal("the last admin is gone")
	}

	admin.post(page+"/remove", "sure", "yes")
	if _, status, _ := admin.get(page); status != 404 {
		t.Error("removed user is still there")
	}
	e.balance(petr, 37950) // the records stay
	if path, _, _ := e.browser().post("/login", "email", "petr@example.org", "password", "another one"); path != "/login" {
		t.Error("a removed user logged in")
	}
	e.addUser("Petr", false) // the email is free again
}

func TestAccount(t *testing.T) {
	e := newEnv(t)
	e.addUser("Boss", true)
	id := e.addUser("Petr", false)
	b, phone := e.loggedIn("Petr"), e.loggedIn("Petr")
	b.post("/account", "name", "Petr <b>", "email", "petr@example.org", "arrival", "2026-01-10T18:00", "departure", "2026-01-17T10:00")
	_, _, page := b.get("/account")
	if !strings.Contains(page, `value="2026-01-10T18:00"`) || strings.Contains(page, "Petr <b>") {
		t.Error(page)
	}
	b.post("/account/password", "current", "wrong", "password", "brand new one", "again", "brand new one")
	if path, _, _ := phone.get("/"); path != "/" {
		t.Error("a wrong current password was accepted")
	}
	b.post("/account/password", "current", testPassword, "password", "brand new one", "again", "brand new one")
	if path, _, _ := phone.get("/"); path != "/login" {
		t.Error("the other device stayed logged in")
	}
	if path, _, _ := b.get("/account"); path != "/account" {
		t.Error("this device was logged out")
	}
	b.get("/qr/lunch")
	b.post("/account/remove", "current", "brand new one")
	if _, err := e.store.User(context.Background(), id); err != nil {
		t.Error("removed with a debt")
	}
}

type fakePrinter struct{ bytes.Buffer }

func (*fakePrinter) Close() error { return nil }

func TestPrintLabel(t *testing.T) {
	e := newEnv(t)
	e.addUser("Boss", true)
	e.addUser("Petr", false)
	admin := e.loggedIn("Boss")
	if _, _, page := admin.get("/admin/qr"); strings.Contains(page, "Vytisknout štítek") {
		t.Error("offers printing without printers")
	}
	e.write("printers.json", `[{"name":"OFFICE","address":"00:11:22:33:44:55"}]`)
	var out fakePrinter
	var dialled string
	var dialErr error
	e.app.dialPrinter = func(mac net.HardwareAddr) (io.WriteCloser, error) {
		dialled = mac.String()
		return &out, dialErr
	}
	if _, status, _ := e.loggedIn("Petr").post("/admin/qr/print", "printer", "OFFICE", "code", "/qr/lunch"); status != 404 || dialled != "" {
		t.Error("a user printed:", status)
	}
	if _, _, page := admin.post("/admin/qr/print", "printer", "NOPE", "code", "/qr/lunch"); !strings.Contains(page, "Vyber tiskárnu") {
		t.Error(page)
	}
	if _, _, page := admin.post("/admin/qr/print", "printer", "OFFICE", "code", "/qr/lunch"); !strings.Contains(page, "Odesláno na OFFICE") {
		t.Error(page)
	}
	if dialled != "00:11:22:33:44:55" {
		t.Error(dialled)
	}
	b := out.Bytes()
	if !bytes.HasPrefix(b, []byte{0x10, 0xFF, 0xF1, 0x03}) || !bytes.HasSuffix(b, []byte{0x1B, 0x4A, 0x70, 0x10, 0xFF, 0xF1, 0x45}) {
		t.Error("wrong start or end of the job")
	}
	header := bytes.Index(b, []byte{0x1D, 0x76, 0x30, 0x00})
	lines := int(b[header+6]) | int(b[header+7])<<8
	if b[header+4] != 48 || lines%32 != 0 || len(b) != header+8+48*lines+7 {
		t.Errorf("%d bytes for %d lines", len(b), lines)
	}
	one := len(b)
	out.Reset()
	admin.post("/admin/qr/print", "printer", "OFFICE", "code", "all")
	if out.Len() < 5*one {
		t.Error("not all labels were sent")
	}
	dialErr = errors.New("host is down")
	if _, _, page := admin.post("/admin/qr/print", "printer", "OFFICE", "code", "/qr/lunch"); !strings.Contains(page, "se nepovedl") {
		t.Error(page)
	}
}

func TestReset(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	petr, eva := e.addUser("Petr", false), e.addUser("Eva", false)
	e.addUser("Boss", true)
	p, v, admin := e.loggedIn("Petr"), e.loggedIn("Eva"), e.loggedIn("Boss")
	fill := func() {
		t.Helper()
		p.get("/qr/bezinka/03")
		p.post("/arrive")
		p.post("/lunch/book", "id", "open")
		p.post("/orders", "name", "Mléko")
		p.post("/orders", "name", "Chleba")
		open, _, _ := e.store.Orders(ctx)
		if _, err := e.store.BuyOrders(ctx, &User{ID: eva, Name: "Eva"}, []Purchase{{open[0].ID, 2000}}); err != nil {
			t.Fatal(err)
		}
		v.post("/sauna/enter", "sure", "yes")
		e.ago(30 * time.Minute)
		v.post("/sauna/leave")
		e.ago(time.Hour)
		p.post("/sauna/heat")
	}
	count := func(want int) {
		t.Helper()
		txs, err := e.store.Transactions(ctx, 0, 0, 100)
		if err != nil || len(txs) != want {
			t.Errorf("%d transactions, want %d (%v)", len(txs), want, err)
		}
	}
	fill()
	count(6)
	if _, status, _ := p.post("/admin/reset", "current", testPassword); status != 404 {
		t.Error("a user reset the app:", status)
	}
	for _, wrong := range []string{"", "wrong"} {
		if _, _, page := admin.post("/admin/reset", "current", wrong); !strings.Contains(page, "Nic se nesmazalo") {
			t.Error(page)
		}
	}
	count(6)

	if _, _, page := admin.post("/admin/reset", "current", testPassword); !strings.Contains(page, "Počet smazaných transakcí: 6.") {
		t.Error(page)
	}
	count(0)
	e.balance(petr, 0)
	e.balance(eva, 0)
	sessions, waiting, err := e.store.Sauna(ctx)
	if err != nil || len(sessions) != 0 || waiting != nil {
		t.Error("the sauna was not reset:", sessions, waiting, err)
	}
	if bookings, _ := e.store.Bookings(ctx); len(bookings) != 0 {
		t.Error(bookings)
	}
	if u, _ := e.store.User(ctx, petr); u.Here() {
		t.Error("the arrival stayed")
	}
	open, bought, _ := e.store.Orders(ctx)
	lunches, _ := e.store.Lunches(ctx)
	items, _ := e.store.Items(ctx, "mlsnik")
	if len(open) != 0 || len(bought) != 0 || len(lunches) != 2 || len(items) != 1 {
		t.Error("deleted too much or too little:", open, bought, lunches, items)
	}

	// everything works afterwards
	p.get("/qr/bezinka/03")
	e.balance(petr, -1200)
}

func TestMailFailureIsExplained(t *testing.T) {
	e := newEnv(t)
	e.addUser("Boss", true)
	id := e.addUser("Petr", false)
	e.app.mail = &Mailer{host: "127.0.0.1", port: 1, user: "robot", password: "tajne", from: "robot@example.org"}
	admin := e.loggedIn("Boss")
	_, _, created := admin.post("/admin/users/new", "name", "Eva", "email", "eva@example.org", "password", "long enough")
	_, _, changed := admin.post(fmt.Sprintf("/admin/users/%d/password", id), "password", "long enough", "send", "yes")
	for _, page := range []string{created, changed} {
		if !strings.Contains(page, "Důvod: ") || !strings.Contains(page, "refused") || !strings.Contains(page, "server 127.0.0.1, port 1, odesílatel robot@example.org") {
			t.Error("the reason is missing:", page)
		}
	}
	long := e.app.mail.explain(errors.New("535 tajne\r\n" + strings.Repeat("ě", 5000)))
	if strings.Contains(long, "tajne") || strings.Contains(long, "\n") || len(long) > 1500 {
		t.Error(long)
	}
}

func TestWelcomeMail(t *testing.T) {
	e := newEnv(t)
	body, err := e.app.welcomeMail(context.Background(), "Jiří <O'Hara>", "jiri@example.org", "abcd-efgh")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Jméno: Jiří <O'Hara>\nMail: jiri@example.org\nHeslo: abcd-efgh\n", "na adrese http://mlsks.test/. Až",
		"fixní, tj. 90 Kč.", "předběžně 60 Kč, takže", "Tvůj Karel Sedláček."} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in %s", want, body)
		}
	}
	if strings.Contains(body, "{{") || strings.Contains(body, "<no value>") {
		t.Error("something was not filled in")
	}

	// the long lines have to survive the encoding
	msg, err := (&Mailer{from: "MlsKS <mlsks@example.org>"}).message("jiri@example.org", "Tvůj účet v MlsKS", body)
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if _, err := msg.WriteTo(&raw); err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(raw.String(), "\r\n") {
		if len(line) > 998 {
			t.Error("a line too long for mail servers:", len(line))
		}
	}
	parsed, err := mail.ReadMessage(&raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.Header.Get("Content-Transfer-Encoding"); got != "quoted-printable" {
		t.Fatal(got)
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(parsed.Body))
	if err != nil || strings.TrimSpace(strings.ReplaceAll(string(decoded), "\r\n", "\n")) != strings.TrimSpace(body) {
		t.Errorf("the mail differs: %v\n%s", err, decoded)
	}
}

func TestTheme(t *testing.T) {
	e := newEnv(t)
	e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	for _, c := range [][2]string{{"dark", `data-theme="dark"`}, {"light", `data-theme="light"`}, {"", ""}, {"x", ""}} {
		_, _, page := b.post("/account/theme", "theme", c[0])
		if c[1] == "" && strings.Contains(page, "data-theme") || !strings.Contains(page, c[1]) {
			t.Errorf("theme %q: %s", c[0], page)
		}
	}
}

func TestLoginLimit(t *testing.T) {
	e := newEnv(t)
	e.addUser("Petr", false)
	b := e.browser()
	for range 10 {
		b.post("/login", "email", "petr@example.org", "password", "wrong")
	}
	if _, status, _ := b.post("/login", "email", "petr@example.org", "password", testPassword); status != 429 {
		t.Error(status)
	}
}
