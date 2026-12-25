package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

// The secrets that the server itself uses are sealed with its key file (internal/secrets),
// as the keys of LLM endpoints are. The store does it for these, so that callers have them
// in plain. Each is bound to its column, its row and the owner of that.
func imageKeyAAD(user string) []byte { return secrets.StoreAAD("user_settings.image_api_key", user) }
func webhookAAD(podID, id string) []byte {
	return secrets.StoreAAD("webhooks.secret_value", podID, id)
}
func pushAAD(column, user, id string) []byte {
	return secrets.StoreAAD("push_devices."+column, user, id)
}

// sealedTables are the tables and columns of these secrets.
var sealedTables = []struct {
	table, key, owner string // key names a row
	columns           []string
	aad               func(column, key, owner string) []byte
}{
	{"user_settings", "user", "user", []string{"image_api_key"}, func(_, user, _ string) []byte { return imageKeyAAD(user) }},
	{"webhooks", "id", "pod_id", []string{"secret_value"}, func(_, id, podID string) []byte { return webhookAAD(podID, id) }},
	{"push_devices", "id", "user", []string{"p256dh", "auth_secret"}, func(column, id, user string) []byte { return pushAAD(column, user, id) }},
}

// SetSealer sets what seals and opens the secrets in the database. Without one none can be
// saved, and those that are sealed cannot be read. Call it before the store is shared.
func (s *SQLiteStore) SetSealer(sealer *secrets.Sealer) { s.sealer = sealer }

// sealing returns what seals a secret for the database. Call it before a transaction begins:
// the first use of the key can ask the database whether anything is sealed already.
func (s *SQLiteStore) sealing() func(plain string, aad []byte) (string, error) {
	unusable := s.sealer.Prepare()
	return func(plain string, aad []byte) (string, error) {
		if plain == "" {
			return "", nil
		}
		sealed, err := "", unusable
		if err == nil {
			sealed, err = s.sealer.Seal(plain, aad)
		}
		if err != nil { // it names the key file, and callers may show the error
			log.Printf("ratchet [ERROR] store: a secret cannot be sealed, so it is not saved: %v", err)
			return "", fmt.Errorf("store: the secret cannot be saved: %w", secrets.ErrKeyUnavailable)
		}
		return sealed, nil
	}
}

// sealIf is setIf for a secret.
func sealIf(c *columnSet, column string, value *string, seal func(string, []byte) (string, error), aad []byte) error {
	if value == nil {
		return nil
	}
	sealed, err := seal(*value, aad)
	if err != nil {
		return err
	}
	c.set(column, sealed)
	return nil
}

// unseal replaces a secret as it is stored by the secret itself. One that an older version
// has stored, and SealStoredSecrets not yet sealed, is plain. If it returns false, the key
// does not open it: the value is then empty, never what is stored.
func (s *SQLiteStore) unseal(value *string, aad []byte) bool {
	if !secrets.IsSealed(*value) {
		return true
	}
	plain, err := s.sealer.Open(*value, aad)
	*value = plain
	return err == nil
}

// migrationScrub is in store_migrations once ScrubSealedSecrets has removed what is left of
// plain secrets, until SealStoredSecrets finds another one.
const migrationScrub = "scrub_plain_secrets"

// SealStoredSecrets seals the secrets that an older version has stored in plain, each table
// in a transaction: cut at any point, a row has its secret either way, and the next start
// goes on. unreadable is the number of sealed ones that the key does not open.
func (s *SQLiteStore) SealStoredSecrets(ctx context.Context) (sealed, unreadable int, err error) {
	seal := s.sealing()
	for _, t := range sealedTables {
		changes, bad := []columnSet{}, 0
		err := func() error {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			var keys []string
			for _, column := range t.columns {
				rows, err := tx.QueryContext(ctx, `SELECT `+t.key+`, `+t.owner+`, `+column+` FROM `+t.table+` WHERE `+column+` != ''`)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var key, owner, value string
					if err := rows.Scan(&key, &owner, &value); err != nil {
						return err
					}
					aad := t.aad(column, key, owner)
					if secrets.IsSealed(value) {
						if !s.unseal(&value, aad) {
							bad++
						}
						continue
					}
					var c columnSet
					if err := sealIf(&c, column, &value, seal, aad); err != nil {
						return err
					}
					keys, changes = append(keys, key), append(changes, c)
				}
				if err := rows.Err(); err != nil {
					return err
				}
			}
			for i, c := range changes {
				if err := c.update(ctx, tx, t.table, t.key, keys[i]); err != nil {
					return err
				}
			}
			if len(changes) > 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM store_migrations WHERE name = ?`, migrationScrub); err != nil {
					return err
				}
			}
			return tx.Commit()
		}()
		if err != nil {
			return sealed, unreadable, fmt.Errorf("store: seal the secrets in %s: %w", t.table, err)
		}
		sealed, unreadable = sealed+len(changes), unreadable+bad
	}
	return sealed, unreadable, nil
}

// ScrubSealedSecrets removes what is left in the database file and its log of secrets that
// were stored in plain: SQLite only marks as free where a value was. As that is so too of
// those that an older version has replaced or deleted, it does it once for every database, and
// again after SealStoredSecrets has sealed any. It writes the database anew, which needs free
// space of up to twice its size. If it fails, the next start tries again.
func (s *SQLiteStore) ScrubSealedSecrets(ctx context.Context) (done bool, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var scrubbed bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM store_migrations WHERE name = ?)`, migrationScrub).Scan(&scrubbed); err != nil || scrubbed {
		return false, err
	}
	// Before it as well as after it, and also if it failed: on a full disk its log otherwise
	// keeps the space that it took, for as long as the server runs or longer. That log can only
	// be emptied while the database file has room for what is new in it, so none may be left
	// to add when the rewrite takes the last space.
	emptyLog := func() error {
		var busy, frames, copied int
		if err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &copied); err != nil {
			return fmt.Errorf("store: empty the log of the database: %w", err)
		}
		if busy != 0 {
			return errors.New("store: another process uses the database, so its log is not emptied")
		}
		return nil
	}
	if err := emptyLog(); err != nil {
		return false, err
	}
	log.Printf("ratchet: rewriting the database once, to remove old copies of secrets that were stored in plain")
	rows, err := conn.QueryContext(ctx, `VACUUM`) // as a query, or the log calls it a write that waits
	if err == nil {
		rows.Next()
		err = rows.Err()
		rows.Close()
	}
	if err != nil {
		err = fmt.Errorf("store: rewrite the database: %w", err)
	}
	if lerr := emptyLog(); err == nil {
		err = lerr
	} else if lerr != nil {
		err = fmt.Errorf("%w; %w", err, lerr)
	}
	if err != nil {
		return false, err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO store_migrations (name, applied_at) VALUES (?, ?)`, migrationScrub, toNanos(nowUTC()))
	return err == nil, err
}

// HasSealedSecrets reports whether anything in the database is sealed with the key file, so
// that no new key is made when that is missing.
func (s *SQLiteStore) HasSealedSecrets(ctx context.Context) (bool, error) {
	var has bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM llm_endpoints WHERE api_key_enc != '' OR headers_enc != '')`).Scan(&has)
	if err != nil || has {
		return has, err
	}
	var query []string
	for _, t := range sealedTables {
		for _, column := range t.columns {
			query = append(query, `SELECT `+column+` FROM `+t.table+` WHERE substr(`+column+`, 1, `+strconv.Itoa(len(secrets.Prefix))+`) = '`+secrets.Prefix+`'`)
		}
	}
	rows, err := s.db.QueryContext(ctx, strings.Join(query, ` UNION ALL `))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return false, err
		}
		if secrets.IsSealed(value) { // and not a plain one that begins like it
			return true, nil
		}
	}
	return false, rows.Err()
}
