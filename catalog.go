package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Item is something with a fixed price. Code identifies it in URLs and QR codes.
type Item struct {
	Code  string `json:"code"`
	Name  string `json:"name"`
	Price Money  `json:"price"`
}

type Lunch struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Cook      string `json:"cook"`
	BookUntil string `json:"book_until"`

	Deadline time.Time `json:"-"`
}

func (l Lunch) Open() bool { return time.Now().Before(l.Deadline) }

// Catalog is the content of prices.json and lunches.json.
type Catalog struct {
	Currency     string `json:"currency"`
	Mlsnik       []Item `json:"mlsnik"`
	Bezinka      []Item `json:"bezinka"`
	SaunaPerHour Money  `json:"sauna_per_hour"`
	LunchPrice   Money  `json:"lunch"`

	Lunches []Lunch `json:"-"`
}

// Item finds something purchasable; kind is also the kind of the resulting transaction.
func (c *Catalog) Item(kind, code string) (Item, bool) {
	var items []Item
	switch kind {
	case "mlsnik":
		items = c.Mlsnik
	case "bezinka":
		items = c.Bezinka
	case "lunch":
		items = []Item{{Name: "Lunch", Price: c.LunchPrice}}
	}
	for _, it := range items {
		if it.Code == code {
			return it, true
		}
	}
	return Item{}, false
}

func (c *Catalog) Lunch(id string) (Lunch, bool) {
	for _, l := range c.Lunches {
		if l.ID == id {
			return l, true
		}
	}
	return Lunch{}, false
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // catches typos in hand-written files
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func loadCatalog(dir string) (*Catalog, error) {
	c := &Catalog{Currency: "Kč"}
	if err := readJSON(filepath.Join(dir, "prices.json"), c); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, "lunches.json"), &c.Lunches); err != nil {
		return nil, err
	}
	if c.SaunaPerHour <= 0 || c.LunchPrice <= 0 {
		return nil, errors.New("prices.json: sauna_per_hour and lunch must be set")
	}
	for _, items := range [][]Item{c.Mlsnik, c.Bezinka} {
		seen := map[string]bool{}
		for i := range items {
			it := &items[i]
			if it.Code == "" {
				it.Code = it.Name
			}
			if it.Name == "" || it.Price <= 0 {
				return nil, fmt.Errorf("prices.json: item %q needs a name and a price", it.Name)
			}
			if seen[it.Code] {
				return nil, fmt.Errorf("prices.json: %q is there twice", it.Code)
			}
			seen[it.Code] = true
		}
	}
	seen := map[string]bool{}
	for i := range c.Lunches {
		l := &c.Lunches[i]
		if l.Name == "" {
			return nil, errors.New("lunches.json: every lunch needs a name")
		}
		var err error
		if l.Deadline, err = parseDeadline(l.BookUntil); err != nil {
			return nil, fmt.Errorf("lunches.json: %s: %w", l.Name, err)
		}
		if l.ID == "" {
			l.ID = l.Name + " " + l.BookUntil
		}
		if seen[l.ID] {
			return nil, fmt.Errorf("lunches.json: %q is there twice", l.ID)
		}
		seen[l.ID] = true
	}
	return c, nil
}

// parseDeadline accepts a date with time, or a date alone, which lasts until the end of that day.
func parseDeadline(s string) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local); err == nil {
		return t, nil
	}
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		return t, fmt.Errorf(`book_until %q must look like "2027-01-11" or "2027-01-11 18:00"`, s)
	}
	return t.AddDate(0, 0, 1).Add(-time.Second), nil // shown as 23:59
}

// CatalogFile re-reads the JSON files when they change, so prices and lunches
// can be edited without a restart. A broken edit is logged and the last good version stays.
type CatalogFile struct {
	dir string

	mu    sync.Mutex
	stamp string
	cur   *Catalog
}

func openCatalog(dir string) (*CatalogFile, error) {
	f := &CatalogFile{dir: dir, stamp: catalogStamp(dir)}
	var err error
	f.cur, err = loadCatalog(dir)
	return f, err
}

func catalogStamp(dir string) string {
	s := ""
	for _, name := range []string{"prices.json", "lunches.json"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil {
			s += fmt.Sprintf("%d/%d ", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	return s
}

func (f *CatalogFile) Get() *Catalog {
	f.mu.Lock()
	defer f.mu.Unlock()
	if stamp := catalogStamp(f.dir); stamp != f.stamp {
		f.stamp = stamp
		if c, err := loadCatalog(f.dir); err != nil {
			log.Printf("keeping the previous catalog: %v", err)
		} else {
			f.cur = c
			log.Print("catalog reloaded")
		}
	}
	return f.cur
}
