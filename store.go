package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3"
)

type head struct {
	id, revision int64
	image        string
	base         sql.NullString
}

func (h head) receipt() string { return fmt.Sprintf("%d:%d:%s", h.id, h.revision, h.image) }

type queryer interface{ QueryRow(string, ...any) *sql.Row }

func lookup(q queryer, name string) (head, error) {
	var h head
	err := q.QueryRow("SELECT id, revision, image, fork_base FROM branches WHERE name=?", name).
		Scan(&h.id, &h.revision, &h.image, &h.base)
	if errors.Is(err, sql.ErrNoRows) {
		return h, fmt.Errorf("unknown branch: %s", name)
	}
	return h, err
}

func transaction(db *sql.DB, f func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

const originalSchema = "CREATE TABLE branches (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, image TEXT NOT NULL)"
const upgrade = `ALTER TABLE branches ADD COLUMN revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE branches ADD COLUMN fork_base TEXT;
CREATE TRIGGER legacy_revision AFTER UPDATE OF image ON branches
WHEN OLD.image <> NEW.image AND OLD.revision = NEW.revision
BEGIN UPDATE branches SET revision = OLD.revision + 1 WHERE id = NEW.id; END;
PRAGMA user_version=1;`

func openStore(dir, initialImage string) (*sql.DB, error) {
	path, err := filepath.Abs(filepath.Join(dir, "heads.db"))
	if err != nil {
		return nil, err
	}
	mode := "rw"
	if initialImage != "" {
		mode = "rwc"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode + "&_txlock=immediate&_busy_timeout=10000"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = prepareSchema(db, initialImage); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func prepareSchema(db *sql.DB, image string) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version >= 1 && version <= 4 && image == "" {
		return nil
	}
	return transaction(db, func(tx *sql.Tx) error {
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version >= 1 && version <= 4 && image == "" {
			return nil
		}
		if version != 0 {
			return fmt.Errorf("unsupported store version: %d", version)
		}
		if image != "" {
			if _, err := tx.Exec(originalSchema); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO branches(name,image) VALUES ('main',?)", image); err != nil {
				return err
			}
		}
		_, err := tx.Exec(upgrade)
		return err
	})
}

func fork(db *sql.DB, parent string, names []string) error {
	return transaction(db, func(tx *sql.Tx) error {
		source, err := lookup(tx, parent)
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare("INSERT INTO branches(name,image,fork_base) VALUES (?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, name := range names {
			if _, err := stmt.Exec(name, source.image, source.receipt()); err != nil {
				return err
			}
		}
		return nil
	})
}

type adoptionRejected string

func (r adoptionRejected) Error() string { return string(r) }

var errHeadMoved = errors.New("branch changed during this turn; retry from its new head")

func adopt(db *sql.DB, parent, child, receipt string) (head, error) {
	var next head
	err := transaction(db, func(tx *sql.Tx) error {
		p, err := lookup(tx, parent)
		if err != nil {
			return err
		}
		c, err := lookup(tx, child)
		if err != nil {
			return err
		}
		if c.receipt() != receipt {
			return adoptionRejected("candidate changed since review")
		}
		if c.id == p.id || !c.base.Valid || c.base.String != p.receipt() {
			return adoptionRejected("candidate was not forked from the current target head")
		}
		if c.revision == 0 {
			return adoptionRejected("candidate has no committed turn")
		}
		if _, err := tx.Exec("UPDATE branches SET image=?, revision=revision+1 WHERE id=?", c.image, p.id); err != nil {
			return err
		}
		next, err = lookup(tx, parent)
		return err
	})
	return next, err
}

func commitTurn(ctx context.Context, db *sql.DB, prev head, image string) (head, error) {
	res, err := db.ExecContext(ctx, "UPDATE branches SET image=?, revision=revision+1 WHERE id=? AND revision=? AND image=?", image, prev.id, prev.revision, prev.image)
	if err != nil {
		return head{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return head{}, err
	}
	if n != 1 {
		return head{}, errHeadMoved
	}
	prev.revision++
	prev.image = image
	return prev, nil
}
