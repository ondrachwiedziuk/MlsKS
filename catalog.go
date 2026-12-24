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
)

// Item is something with a fixed price. Code identifies it in URLs and QR codes.
type Item struct {
	Code  string `json:"code"`
	Name  string `json:"name"`
	Price Money  `json:"price"`
}

// Catalog is the content of prices.json.
type Catalog struct {
	Currency     string `json:"currency"`
	Mlsnik       []Item `json:"mlsnik"` // only for the first start, see mlsnik.go
	Bezinka      []Item `json:"bezinka"`
	SaunaPerHour Money  `json:"sauna_per_hour"`
	LunchPrice   Money  `json:"lunch"` // only for the first start, see lunches.go
}

// Item finds a drink; kind is also the kind of the resulting transaction.
func (c *Catalog) Item(kind, code string) (Item, bool) {
	var items []Item
	switch kind {
	case "bezinka":
		items = c.Bezinka
	}
	for _, it := range items {
		if it.Code == code {
			return it, true
		}
	}
	return Item{}, false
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
	if c.SaunaPerHour <= 0 {
		return nil, errors.New("prices.json: sauna_per_hour must be set")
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
	return c, nil
}

// CatalogFile re-reads prices.json when it changes, so prices can be edited without a restart. A broken edit is logged and the last good version stays.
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
	fi, err := os.Stat(filepath.Join(dir, "prices.json"))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", fi.ModTime().UnixNano(), fi.Size())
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
