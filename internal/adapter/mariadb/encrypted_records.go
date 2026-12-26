package mariadb

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/imalimin/mass/internal/app/identity"
)

func escapeLikePrefix(prefix string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(prefix) + "%"
}

func (s *Store) SaveEncryptedRecord(ctx context.Context, actor, space string, rec identity.EncryptedRecord, auditTargetID string) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO encrypted_records(space_id,owner_id,name,key_id,ciphertext,metadata,updated_at) VALUES(?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE key_id=VALUES(key_id),ciphertext=VALUES(ciphertext),metadata=VALUES(metadata),updated_at=VALUES(updated_at)",
			space, rec.OwnerID, rec.Name, rec.KeyID, rec.Ciphertext, []byte(rec.Metadata), rec.UpdatedAt,
		); err != nil {
			return err
		}
		return audit(ctx, tx, actor, space, "encrypted_record.saved", auditTargetID)
	})
}

func (s *Store) EncryptedRecordMeta(ctx context.Context, actor, space, ownerID, name string) (meta identity.EncryptedRecordMeta, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		var raw []byte
		if e := q.QueryRowContext(ctx,
			"SELECT space_id,owner_id,name,metadata,updated_at FROM encrypted_records WHERE space_id=? AND owner_id=? AND name=?",
			space, ownerID, name,
		).Scan(&meta.SpaceID, &meta.OwnerID, &meta.Name, &raw, &meta.UpdatedAt); e != nil {
			return e
		}
		meta.Metadata = json.RawMessage(raw)
		meta.UpdatedAt = meta.UpdatedAt.UTC()
		return nil
	})
	return
}

func (s *Store) EncryptedRecordMetas(ctx context.Context, actor, space, ownerID, namePrefix string) (items []identity.EncryptedRecordMeta, err error) {
	items = []identity.EncryptedRecordMeta{}
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		var rows *sql.Rows
		var e error
		if namePrefix == "" {
			rows, e = q.QueryContext(ctx,
				"SELECT space_id,owner_id,name,metadata,updated_at FROM encrypted_records WHERE space_id=? AND owner_id=? ORDER BY name",
				space, ownerID,
			)
		} else {
			rows, e = q.QueryContext(ctx,
				"SELECT space_id,owner_id,name,metadata,updated_at FROM encrypted_records WHERE space_id=? AND owner_id=? AND name LIKE ? ESCAPE '\\\\' ORDER BY name",
				space, ownerID, escapeLikePrefix(namePrefix),
			)
		}
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var meta identity.EncryptedRecordMeta
			var raw []byte
			if e = rows.Scan(&meta.SpaceID, &meta.OwnerID, &meta.Name, &raw, &meta.UpdatedAt); e != nil {
				return e
			}
			meta.Metadata = json.RawMessage(raw)
			meta.UpdatedAt = meta.UpdatedAt.UTC()
			items = append(items, meta)
		}
		return rows.Err()
	})
	return
}

func (s *Store) ResolveEncryptedRecord(ctx context.Context, actor, space, ownerID, name string) (rec identity.EncryptedRecord, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		var raw []byte
		if e := q.QueryRowContext(ctx,
			"SELECT space_id,owner_id,name,key_id,ciphertext,metadata,updated_at FROM encrypted_records WHERE space_id=? AND owner_id=? AND name=?",
			space, ownerID, name,
		).Scan(&rec.SpaceID, &rec.OwnerID, &rec.Name, &rec.KeyID, &rec.Ciphertext, &raw, &rec.UpdatedAt); e != nil {
			return e
		}
		rec.Metadata = json.RawMessage(raw)
		rec.UpdatedAt = rec.UpdatedAt.UTC()
		return nil
	})
	return
}

func (s *Store) ResolveSharedEncryptedRecord(ctx context.Context, actor, space, sourceSpace, ownerID, name string) (rec identity.EncryptedRecord, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		var raw []byte
		if e := q.QueryRowContext(ctx,
			"SELECT space_id,owner_id,name,key_id,ciphertext,metadata,updated_at FROM encrypted_records WHERE space_id=? AND owner_id=? AND name=?",
			sourceSpace, ownerID, name,
		).Scan(&rec.SpaceID, &rec.OwnerID, &rec.Name, &rec.KeyID, &rec.Ciphertext, &raw, &rec.UpdatedAt); e != nil {
			return e
		}
		rec.Metadata = json.RawMessage(raw)
		rec.UpdatedAt = rec.UpdatedAt.UTC()
		return nil
	})
	return
}

func (s *Store) DeleteEncryptedRecord(ctx context.Context, actor, space, ownerID, name, auditTargetID string) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM encrypted_records WHERE space_id=? AND owner_id=? AND name=?",
			space, ownerID, name,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return audit(ctx, tx, actor, space, "encrypted_record.deleted", auditTargetID)
		}
		return nil
	})
}

func (s *Store) DeleteEncryptedRecordsByOwner(ctx context.Context, actor, space, ownerID, auditTargetID string) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM encrypted_records WHERE space_id=? AND owner_id=?",
			space, ownerID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return audit(ctx, tx, actor, space, "encrypted_record.deleted", auditTargetID)
		}
		return nil
	})
}
