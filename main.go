// MlsKS keeps track of what people owe for snacks, drinks, sauna, lunches and shared expenses.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	loc, err := time.LoadLocation(cmp.Or(os.Getenv("TZ"), "Europe/Prague"))
	if err != nil {
		return err
	}
	time.Local = loc

	baseURL := strings.TrimRight(cmp.Or(os.Getenv("BASE_URL"), "http://localhost:8080"), "/")
	if u, err := url.Parse(baseURL); err != nil || u.Host == "" || u.Path != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("BASE_URL %q must look like https://mlsks.example.org", baseURL)
	}
	dataDir := cmp.Or(os.Getenv("DATA_DIR"), "data")
	catalog, err := openCatalog(dataDir)
	if err != nil {
		return err
	}
	mailer, err := mailerFromEnv()
	if err != nil {
		return err
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is not set")
	}
	store, err := openStore(ctx, dbURL)
	if err != nil {
		return err
	}
	defer store.db.Close()
	if err := firstAdmin(ctx, store); err != nil {
		return err
	}

	app, err := newApp(store, catalog, mailer, baseURL, dataDir)
	if err != nil {
		return err
	}
	if err := store.ImportItems(ctx, "mlsnik", catalog.Get().Mlsnik); err != nil {
		return err
	}
	if err := store.ImportItems(ctx, "bezinka", catalog.Get().Bezinka); err != nil {
		return err
	}
	if err := store.ImportLunches(ctx, dataDir); err != nil {
		return err
	}
	if err := store.ImportPrice(ctx, lunchPrice, catalog.Get().LunchPrice); err != nil {
		return err
	}
	if err := store.ImportPrice(ctx, saunaPrice, catalog.Get().SaunaPerHour); err != nil {
		return err
	}
	if err := store.adoptSaunaPrice(ctx); err != nil {
		return err
	}
	go func() {
		for range time.Tick(time.Minute) {
			if err := store.CloseForgottenVisits(ctx); err != nil && ctx.Err() == nil {
				log.Printf("closing forgotten sauna visits: %v", err)
			}
		}
	}()
	srv := &http.Server{
		Addr:              cmp.Or(os.Getenv("LISTEN"), ":8080"),
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	log.Printf("listening on %s, serving %s", srv.Addr, baseURL)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// firstAdmin creates the account that creates all the others.
func firstAdmin(ctx context.Context, store *Store) error {
	ok, err := store.HasAdmin(ctx)
	if ok || err != nil {
		return err
	}
	email, password := os.Getenv("ADMIN_EMAIL"), os.Getenv("ADMIN_PASSWORD")
	if email == "" || password == "" {
		return errors.New("there is no admin yet: set ADMIN_EMAIL and ADMIN_PASSWORD for the first start")
	}
	if err := checkPassword(password); err != nil {
		return fmt.Errorf("ADMIN_PASSWORD: %w", err)
	}
	if _, err := store.CreateUser(ctx, cmp.Or(os.Getenv("ADMIN_NAME"), "Správce"), email, password, true); err != nil {
		return err
	}
	log.Printf("created admin %s", email)
	return nil
}
