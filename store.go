package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

//go:embed schema.sql
var schema string

const undoWindow = 10 * time.Minute

type User struct {
	ID           int64
	Name         string
	Email        string
	PasswordHash string
	IsAdmin      bool
	Arrival      *time.Time
	Departure    *time.Time
	Balance      Money
}

// Here tells whether the user is at the event.
func (u *User) Here() bool { return u.Arrival != nil && u.Departure == nil }

type Transaction struct {
	ID          int64
	UserID      int64
	Kind        string
	Ref         string
	Name        string
	Description string
	Admin       bool
	Amount      Money
	CreatedAt   time.Time
	UserName    string
	EditedAt    *time.Time // corrected by an admin, or by whoever noted a sauna visit
	IsVisit     bool       // a sauna visit, whose price is computed
}

// NoMoney tells whether the transaction only notes that something happened.
func (t Transaction) NoMoney() bool {
	return t.Kind == "arrival" || t.Kind == "departure" || t.Kind == "lunch_booking"
}

func (t Transaction) IsShared() bool { return t.Kind == "shared" || t.Kind == "shared_paid" }

// CanUndo tells whether the owner may still take the transaction back.
func (t Transaction) CanUndo() bool {
	return slices.Contains(undoable, t.Kind) && time.Since(t.CreatedAt) < undoWindow
}

var undoable = []string{"mlsnik", "bezinka", "lunch", "shared_paid"}

var (
	errNotFound  = pgx.ErrNoRows
	errEmailUsed = errors.New("tento e-mail už používá jiný účet")
	errLastAdmin = errors.New("tohle je jediný správce, nejdřív jmenuj dalšího")
	errDuplicate = errors.New("už je to uložené")
	errGone      = errors.New("někdo z vybraných už nemá účet")
)

type Store struct{ db *pgxpool.Pool }

func openStore(ctx context.Context, url string) (*Store, error) {
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("preparing the database: %w", err)
	}
	return &Store{db}, nil
}

func isUnique(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == constraint
}

// ---- passwords ----

// passwordInput mixes the user id into the password. SHA-256 only gets the result
// under bcrypt's 72-byte limit; bcrypt does the actual protection.
func passwordInput(id int64, password string) []byte {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%s", id, password))
	return base64.StdEncoding.AppendEncode(nil, sum[:])
}

var bcryptCost = bcrypt.DefaultCost // tests lower it

func hashPassword(id int64, password string) (string, error) {
	h, err := bcrypt.GenerateFromPassword(passwordInput(id, password), bcryptCost)
	return string(h), err
}

func (u *User) CheckPassword(password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), passwordInput(u.ID, password)) == nil
}

// ---- users ----

const userColumns = `u.id, u.name, u.email, u.password_hash, u.is_admin, u.arrival, u.departure, u.balance`

func scanUser(row pgx.CollectableRow) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Name, &u.Email, &u.PasswordHash, &u.IsAdmin, &u.Arrival, &u.Departure, &u.Balance)
	return &u, err
}

func (s *Store) oneUser(ctx context.Context, tail string, args ...any) (*User, error) {
	rows, _ := s.db.Query(ctx, `SELECT `+userColumns+` FROM users u `+tail, args...)
	return pgx.CollectExactlyOneRow(rows, scanUser)
}

func (s *Store) Users(ctx context.Context) ([]*User, error) {
	rows, _ := s.db.Query(ctx, `SELECT `+userColumns+` FROM users u WHERE removed_at IS NULL ORDER BY lower(name), id`)
	return pgx.CollectRows(rows, scanUser)
}

func (s *Store) User(ctx context.Context, id int64) (*User, error) {
	return s.oneUser(ctx, `WHERE u.id = $1 AND removed_at IS NULL`, id)
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	return s.oneUser(ctx, `WHERE lower(u.email) = lower($1) AND removed_at IS NULL`, email)
}

func (s *Store) HasAdmin(ctx context.Context) (ok bool, err error) {
	err = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE is_admin AND removed_at IS NULL)`).Scan(&ok)
	return
}

func (s *Store) CreateUser(ctx context.Context, name, email, password string, admin bool) (int64, error) {
	// The hash includes the id, so the id has to be known before the insert.
	var id int64
	if err := s.db.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('users', 'id'))`).Scan(&id); err != nil {
		return 0, err
	}
	hash, err := hashPassword(id, password)
	if err != nil {
		return 0, err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO users (id, name, email, password_hash, is_admin) VALUES ($1, $2, $3, $4, $5)`,
		id, name, email, hash, admin)
	if isUnique(err, "users_email") {
		return 0, errEmailUsed
	}
	return id, err
}

// keepOneAdmin fails when id is the only admin. It locks the admins, so two of them
// cannot step down at the same moment.
func keepOneAdmin(ctx context.Context, tx pgx.Tx, id int64) error {
	rows, _ := tx.Query(ctx, `SELECT id FROM users WHERE is_admin AND removed_at IS NULL ORDER BY id FOR NO KEY UPDATE`)
	admins, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	if len(admins) == 1 && admins[0] == id {
		return errLastAdmin
	}
	return nil
}

func (s *Store) UpdateUser(ctx context.Context, u *User) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if !u.IsAdmin {
			if err := keepOneAdmin(ctx, tx, u.ID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE users SET name = $2, email = $3, is_admin = $4, arrival = $5, departure = $6
			WHERE id = $1`, u.ID, u.Name, u.Email, u.IsAdmin, u.Arrival, u.Departure)
		if isUnique(err, "users_email") {
			return errEmailUsed
		}
		return err
	})
}

// SetPassword also logs the user out everywhere.
func (s *Store) SetPassword(ctx context.Context, id int64, password string) error {
	hash, err := hashPassword(id, password)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, id, hash); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, id)
		return err
	})
}

func (s *Store) RemoveUser(ctx context.Context, id int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := keepOneAdmin(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET removed_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, id)
		return err
	})
}

// ---- sessions ----

func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

func (s *Store) CreateSession(ctx context.Context, token string, userID int64, expires time.Time) error {
	if _, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now()`); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		tokenHash(token), userID, expires)
	return err
}

func (s *Store) SessionUser(ctx context.Context, token string) (*User, error) {
	return s.oneUser(ctx, `JOIN sessions s ON s.user_id = u.id
		WHERE s.token_hash = $1 AND s.expires_at > now() AND u.removed_at IS NULL`, tokenHash(token))
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash(token))
	return err
}

// ---- transactions ----

const transactionSelect = `SELECT t.id, t.user_id, t.kind, t.ref, t.name, t.description, t.admin, t.amount, t.created_at, u.name,
		t.edited_at, EXISTS (SELECT 1 FROM sauna_visits v WHERE v.transaction_id = t.id)
	FROM transactions t JOIN users u ON u.id = t.user_id `

func scanTransaction(row pgx.CollectableRow) (Transaction, error) {
	var t Transaction
	err := row.Scan(&t.ID, &t.UserID, &t.Kind, &t.Ref, &t.Name, &t.Description, &t.Admin, &t.Amount, &t.CreatedAt, &t.UserName, &t.EditedAt, &t.IsVisit)
	return t, err
}

// Transactions lists newest first. userID 0 means everyone; before 0 means from the newest.
func (s *Store) Transactions(ctx context.Context, userID, before int64, limit int) ([]Transaction, error) {
	rows, _ := s.db.Query(ctx, transactionSelect+`WHERE ($1 = 0 OR t.user_id = $1) AND ($2 = 0 OR t.id < $2)
		ORDER BY t.id DESC LIMIT $3`, userID, before, limit)
	return pgx.CollectRows(rows, scanTransaction)
}

func (s *Store) Transaction(ctx context.Context, userID, id int64) (Transaction, error) {
	rows, _ := s.db.Query(ctx, transactionSelect+`WHERE t.id = $1 AND t.user_id = $2`, id, userID)
	return pgx.CollectExactlyOneRow(rows, scanTransaction)
}

// AnyTransaction is for admins, who may open transactions of everybody.
func (s *Store) AnyTransaction(ctx context.Context, id int64) (Transaction, error) {
	rows, _ := s.db.Query(ctx, transactionSelect+`WHERE t.id = $1`, id)
	return pgx.CollectExactlyOneRow(rows, scanTransaction)
}

// SharedPayment returns the payer's transaction and everyone's shares.
func (s *Store) SharedPayment(ctx context.Context, ref string) (paid Transaction, shares []Transaction, err error) {
	rows, _ := s.db.Query(ctx, transactionSelect+`WHERE t.ref = $1 AND t.kind IN ('shared', 'shared_paid')
		ORDER BY t.kind = 'shared_paid' DESC, t.id`, ref)
	all, err := pgx.CollectRows(rows, scanTransaction)
	if err != nil {
		return paid, nil, err
	}
	if len(all) == 0 || all[0].Kind != "shared_paid" {
		return paid, nil, errNotFound
	}
	return all[0], all[1:], nil
}

const insertTransaction = `INSERT INTO transactions (user_id, kind, ref, name, description, admin, amount)
	VALUES ($1, $2, $3, $4, $5, $6, $7) `

func (s *Store) AddTransaction(ctx context.Context, t Transaction) (id int64, err error) {
	err = s.db.QueryRow(ctx, insertTransaction+`RETURNING id`,
		t.UserID, t.Kind, t.Ref, t.Name, t.Description, t.Admin, t.Amount).Scan(&id)
	return
}

// lockUsers takes the row locks in a fixed order, so that shared expenses with
// overlapping people cannot deadlock. NO KEY matters: a plain FOR UPDATE would clash
// with the foreign key check of a concurrent purchase, which is another deadlock.
// It returns how many of the users are active.
func lockUsers(ctx context.Context, tx pgx.Tx, ids []int64) (int, error) {
	rows, _ := tx.Query(ctx, `SELECT removed_at IS NULL FROM users WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, ids)
	active, err := pgx.CollectRows(rows, pgx.RowTo[bool])
	n := 0
	for _, a := range active {
		if a {
			n++
		}
	}
	return n, err
}

// Undo removes a recent transaction of the user; for a shared expense, everyone's part of it.
func (s *Store) Undo(ctx context.Context, userID, id int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var kind, ref string
		err := tx.QueryRow(ctx, `SELECT kind, ref FROM transactions
			WHERE id = $1 AND user_id = $2 AND kind = ANY($3) AND created_at > now() - $4::interval`,
			id, userID, undoable, undoWindow).Scan(&kind, &ref)
		if err != nil {
			return err
		}
		if kind != "shared_paid" {
			_, err = tx.Exec(ctx, `DELETE FROM transactions WHERE id = $1`, id)
			return err
		}
		return removeShared(ctx, tx, ref)
	})
}

// SaveTransaction stores an admin's correction of an ordinary transaction, which may also
// move it to another user. Sauna visits and shared payments have their own ways.
// Like Undo, it locks the transaction before the users.
func (s *Store) SaveTransaction(ctx context.Context, t Transaction) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var owner int64
		err := tx.QueryRow(ctx, `SELECT user_id FROM transactions WHERE id = $1 AND kind = $2 FOR UPDATE`, t.ID, t.Kind).Scan(&owner)
		if err != nil {
			return err
		}
		if owner != t.UserID {
			if _, err := lockUsers(ctx, tx, []int64{owner, t.UserID}); err != nil {
				return err
			}
			active, err := lockUsers(ctx, tx, []int64{t.UserID})
			if err != nil {
				return err
			}
			if active != 1 {
				return errGone
			}
		}
		_, err = tx.Exec(ctx, `UPDATE transactions SET user_id = $2, name = $3, description = $4, amount = $5,
			created_at = $6, edited_at = now() WHERE id = $1`, t.ID, t.UserID, t.Name, t.Description, t.Amount, t.CreatedAt)
		return err
	})
}

func (s *Store) RemoveTransaction(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `DELETE FROM transactions WHERE id = $1`, id)
	return err
}

// SaveShared corrects a whole shared payment. The payer is credited with the sum of the
// shares, so the two sides cannot differ. People may be added or left out.
func (s *Store) SaveShared(ctx context.Context, paid Transaction, shares []Share) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT DISTINCT user_id FROM transactions WHERE ref = $1 AND kind IN ('shared', 'shared_paid')`, paid.Ref)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		keep := []int64{}
		var added []int64
		var total Money
		for _, sh := range shares {
			total += sh.Amount
			keep = append(keep, sh.UserID)
			if !slices.Contains(ids, sh.UserID) {
				added = append(added, sh.UserID)
			}
		}
		if _, err := lockUsers(ctx, tx, append(ids, added...)); err != nil {
			return err
		}
		if active, err := lockUsers(ctx, tx, added); err != nil {
			return err
		} else if active != len(added) {
			return errGone
		}
		tag, err := tx.Exec(ctx, `UPDATE transactions SET name = $2, description = $3, amount = $4, created_at = $5, edited_at = now()
			WHERE id = $1 AND kind = 'shared_paid'`, paid.ID, paid.Name, paid.Description, total, paid.CreatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM transactions WHERE ref = $1 AND kind = 'shared' AND NOT user_id = ANY($2)`, paid.Ref, keep); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE orders SET price = $2 WHERE 'order-' || id = $1`, paid.Ref, total); err != nil {
			return err
		}
		note := sharedNote(paid.UserName, paid.Description)
		for _, sh := range shares {
			tag, err := tx.Exec(ctx, `UPDATE transactions SET name = $3, description = $4, amount = $5, created_at = $6, edited_at = now()
				WHERE ref = $1 AND kind = 'shared' AND user_id = $2`, paid.Ref, sh.UserID, paid.Name, note, -sh.Amount, paid.CreatedAt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				continue
			}
			_, err = tx.Exec(ctx, `INSERT INTO transactions (user_id, kind, ref, name, description, amount, created_at, edited_at)
				VALUES ($1, 'shared', $2, $3, $4, $5, $6, now())`, sh.UserID, paid.Ref, paid.Name, note, -sh.Amount, paid.CreatedAt)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Reset deletes all transactions, everything that belongs to them and the shopping list, for
// example after trying the app out. Accounts, prices and lunches stay.
func (s *Store) Reset(ctx context.Context) (deleted int64, err error) {
	// changeSauna locks the sauna and all users, so nothing can be charged meanwhile.
	err = s.changeSauna(ctx, func(tx pgx.Tx, _ time.Time) error {
		tag, err := tx.Exec(ctx, `DELETE FROM transactions`) // with sauna visits; the trigger clears the balances
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected()
		for _, sql := range []string{
			`DELETE FROM sauna_heats`,
			`DELETE FROM orders`,
			`UPDATE users SET arrival = NULL, departure = NULL WHERE arrival IS NOT NULL OR departure IS NOT NULL`,
		} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return err
			}
		}
		return nil
	})
	return
}

// RemoveShared deletes everyone's part of a shared payment.
func (s *Store) RemoveShared(ctx context.Context, ref string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return removeShared(ctx, tx, ref) })
}

func removeShared(ctx context.Context, tx pgx.Tx, ref string) error {
	rows, _ := tx.Query(ctx, `SELECT DISTINCT user_id FROM transactions WHERE ref = $1 AND kind IN ('shared', 'shared_paid')`, ref)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	if _, err := lockUsers(ctx, tx, ids); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM transactions WHERE ref = $1 AND kind IN ('shared', 'shared_paid')`, ref); err != nil {
		return err
	}
	// If it was for something from the shopping list, it has to be bought again.
	_, err = tx.Exec(ctx, `UPDATE orders SET bought_by = NULL, bought_at = NULL, price = 0 WHERE 'order-' || id = $1`, ref)
	return err
}

func sharedNote(payer, description string) string {
	note := "Platí: " + payer
	if description != "" {
		note += " · " + description
	}
	return note
}

// ---- arrival and departure ----

// Arrive notes that the user came to the event. It returns false when they already were there.
func (s *Store) Arrive(ctx context.Context, userID int64) (bool, error) {
	return s.notePresence(ctx, userID, "arrival", "Příjezd", `UPDATE users SET arrival = now(), departure = NULL
		WHERE id = $1 AND (arrival IS NULL OR departure IS NOT NULL)`)
}

// Depart notes that the user left the event. It returns false when they were not there.
func (s *Store) Depart(ctx context.Context, userID int64) (bool, error) {
	return s.notePresence(ctx, userID, "departure", "Odjezd", `UPDATE users SET departure = now()
		WHERE id = $1 AND arrival IS NOT NULL AND departure IS NULL`)
}

// notePresence changes the user and, if that changed anything, adds an empty transaction,
// which keeps the history of people who come and go repeatedly.
func (s *Store) notePresence(ctx context.Context, userID int64, kind, name, update string) (changed bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, update, userID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		changed = true
		_, err = tx.Exec(ctx, insertTransaction, userID, kind, "", name, "", false, 0)
		return err
	})
	return changed, err
}

// ---- lunch ----

func (s *Store) BookLunch(ctx context.Context, userID int64, l Lunch) error {
	_, err := s.db.Exec(ctx, insertTransaction+`ON CONFLICT DO NOTHING`,
		userID, "lunch_booking", l.ID, "Přihláška na oběd", l.note(), false, 0)
	return err
}

func (s *Store) CancelLunch(ctx context.Context, userID int64, l Lunch) error {
	_, err := s.db.Exec(ctx, `DELETE FROM transactions WHERE user_id = $1 AND ref = $2 AND kind = 'lunch_booking'`, userID, l.ID)
	return err
}

type Booking struct {
	UserID int64
	Name   string
}

// Bookings returns who booked, by lunch id.
func (s *Store) Bookings(ctx context.Context) (map[string][]Booking, error) {
	rows, err := s.db.Query(ctx, `SELECT t.ref, u.id, u.name FROM transactions t JOIN users u ON u.id = t.user_id
		WHERE t.kind = 'lunch_booking' AND u.removed_at IS NULL ORDER BY lower(u.name), u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string][]Booking{}
	for rows.Next() {
		var ref string
		var b Booking
		if err := rows.Scan(&ref, &b.UserID, &b.Name); err != nil {
			return nil, err
		}
		m[ref] = append(m[ref], b)
	}
	return m, rows.Err()
}

// ---- shared expenses ----

type Share struct {
	UserID int64
	Amount Money
}

// AddShared credits the payer with the total and charges everyone their share.
// ref makes a repeated submit of the same form return errDuplicate.
func (s *Store) AddShared(ctx context.Context, payer *User, ref, name, description string, shares []Share) (id int64, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		id, err = addShared(ctx, tx, payer, ref, name, description, shares)
		return err
	})
	return
}

func addShared(ctx context.Context, tx pgx.Tx, payer *User, ref, name, description string, shares []Share) (id int64, err error) {
	ids := []int64{payer.ID}
	var total Money
	for _, sh := range shares {
		total += sh.Amount
		if !slices.Contains(ids, sh.UserID) {
			ids = append(ids, sh.UserID)
		}
	}
	active, err := lockUsers(ctx, tx, ids)
	if err != nil {
		return 0, err
	}
	if active != len(ids) {
		return 0, errGone
	}
	err = tx.QueryRow(ctx, insertTransaction+`RETURNING id`,
		payer.ID, "shared_paid", ref, name, description, false, total).Scan(&id)
	if isUnique(err, "one_payer_per_shared") {
		return 0, errDuplicate
	}
	if err != nil {
		return 0, err
	}
	note := sharedNote(payer.Name, description)
	for _, sh := range shares {
		if _, err := tx.Exec(ctx, insertTransaction, sh.UserID, "shared", ref, name, note, false, -sh.Amount); err != nil {
			return 0, err
		}
	}
	return id, nil
}
