package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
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
	if got := saunaPrice(6000, 90*time.Minute); got != 9000 {
		t.Error(got)
	}
	for _, d := range []time.Duration{2 * time.Hour, 2*time.Hour + time.Second, 20 * time.Hour} {
		if got := saunaPrice(6000, d); got != 12000 {
			t.Error(d, got)
		}
	}
	if got := saunaPrice(6000, -time.Minute); got != 0 {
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

	req, _ = http.NewRequest("POST", e.srv.URL+"/buy/mlsnik", strings.NewReader("item=Tatranka"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if _, status, _ := b.do(req); status != 403 {
		t.Error("cross-site POST:", status)
	}
	e.balance(id, -9000)
}

func TestMlsnikAndPriceReload(t *testing.T) {
	e := newEnv(t)
	id := e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	if _, _, page := b.get("/buy/mlsnik?item=Tatranka"); !strings.Contains(page, "15\u00a0Kč") {
		t.Error(page)
	}
	e.balance(id, 0)
	b.post("/buy/mlsnik", "item", "Tatranka")
	e.balance(id, -1500)
	e.write("prices.json", `{"mlsnik":[{"name":"Tatranka","price":17.5}],"sauna_per_hour":60,"lunch":90}`)
	b.post("/buy/mlsnik", "item", "Tatranka")
	e.balance(id, -3250)
	e.write("prices.json", `{broken`)
	b.post("/buy/mlsnik", "item", "Tatranka")
	e.balance(id, -5000)
}

func TestSauna(t *testing.T) {
	e := newEnv(t)
	id := e.addUser("Petr", false)
	b := e.loggedIn("Petr")
	if path, _, page := b.get("/qr/sauna/leave"); path != "/sauna" || !strings.Contains(page, "V sauně teď nejsi") {
		t.Error(path)
	}
	b.get("/qr/sauna/enter")
	if _, _, page := b.get("/qr/sauna/enter"); !strings.Contains(page, "V sauně už jsi") {
		t.Error("second entry was not noticed")
	}
	e.balance(id, 0)
	if _, err := e.store.db.Exec(context.Background(), `UPDATE transactions SET created_at = now() - interval '90 minutes'`); err != nil {
		t.Fatal(err)
	}
	path, _, page := b.get("/qr/sauna/leave")
	if !strings.HasPrefix(path, "/tx/") || !strings.Contains(page, "1 h 30 min") {
		t.Errorf("%s %s", path, page)
	}
	e.balance(id, -9000)
	// forgetting to leave costs two hours, not the whole night
	b.get("/qr/sauna/enter")
	if _, err := e.store.db.Exec(context.Background(), `UPDATE transactions SET created_at = now() - interval '14 hours' WHERE kind = 'sauna_open'`); err != nil {
		t.Fatal(err)
	}
	if _, _, page := b.get("/qr/sauna/leave"); !strings.Contains(page, "(14 h), účtováno 2 h") {
		t.Error(page)
	}
	e.balance(id, -21000)
	if txs, _ := e.store.Transactions(context.Background(), id, 0, 10); len(txs) != 2 {
		t.Errorf("%d transactions, want one per visit", len(txs))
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

	for _, path := range []string{"/admin", "/admin/transactions", "/admin/qr", "/admin/users/new", page} {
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
