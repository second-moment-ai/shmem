package accountdb

import (
	"fmt"
	"time"
)

// ByUser lists the sign-ins bound to the account whose id is user,
// ordered by email. An account has one sign-in, unless it was bound to
// more than one email.
func (d *DB) ByUser(user string) ([]Account, error) {
	rows, err := d.db.Query(`SELECT email, user, root, name, created_at, last_login FROM accounts WHERE user = ? ORDER BY email`, user)
	if err != nil {
		return nil, fmt.Errorf("find account %s: %w", user, err)
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var created, last int64
		if err := rows.Scan(&a.Email, &a.User, &a.Root, &a.Name, &created, &last); err != nil {
			return nil, fmt.Errorf("find account %s: %w", user, err)
		}
		a.CreatedAt, a.LastLogin = time.Unix(created, 0), time.Unix(last, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteUser removes every sign-in bound to the account whose id is
// user and reports how many it removed. Its data root is left on disk:
// deleting the data is the caller's step (see package accountdelete).
// The same hooks as a provision run after, so the server's view of its
// accounts drops it. A second call removes nothing.
//
// Once the row is gone, a later sign-in with the same email is a first
// sign-in: it gets a new, empty account and a new root.
func (d *DB) DeleteUser(user string) (int, error) {
	d.provisionMu.Lock()
	res, err := d.db.Exec(`DELETE FROM accounts WHERE user = ?`, user)
	d.provisionMu.Unlock()
	if err != nil {
		return 0, fmt.Errorf("delete account %s: %w", user, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return 0, nil
	}
	if err := d.loadNames(); err != nil {
		return int(n), err
	}
	d.runHooks()
	return int(n), nil
}
