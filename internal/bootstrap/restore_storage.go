package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/adapter/tos"
	"github.com/imalimin/mass/internal/app/evaluation"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

// RestoreStorage copies retained TOS bytes into a distinct namespace.
// Session and catalog keys are resolved using the target configuration.
func RestoreStorage(ctx context.Context, source, target Config, expectedDatabase string) (result storage.RestoreResult, err error) {
	fromDB, err := mysql.ParseDSN(strings.TrimSpace(source.Database.DSN))
	if err != nil {
		return result, errors.New("invalid source database configuration")
	}
	toDB, err := mysql.ParseDSN(strings.TrimSpace(target.Database.DSN))
	if err != nil {
		return result, errors.New("invalid target database configuration")
	}
	if toDB.DBName == "" || fromDB.DBName == toDB.DBName || expectedDatabase != toDB.DBName {
		return result, errors.New("restore requires a distinct database matching --expect-database")
	}
	fromPrefix, toPrefix := strings.TrimSuffix(source.TOS.Prefix, "/")+"/", strings.TrimSuffix(target.TOS.Prefix, "/")+"/"
	if strings.HasPrefix(fromPrefix, toPrefix) || strings.HasPrefix(toPrefix, fromPrefix) {
		return result, errors.New("restore requires disjoint source and target object prefixes")
	}
	open := func(c Config) (*tos.Store, error) {
		return tos.New(strings.TrimSpace(c.TOS.Endpoint), strings.TrimSpace(c.TOS.Region), strings.TrimSpace(c.TOS.Bucket), strings.TrimSpace(c.TOS.AccessKey), strings.TrimSpace(c.TOS.SecretKey))
	}
	from, err := open(source)
	if err != nil {
		return result, err
	}
	defer from.Client.Close()
	to, err := open(target)
	if err != nil {
		return result, err
	}
	defer to.Client.Close()
	key, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(target.Secrets.MasterKey))
	cipher, err := secrets.New(key)
	if err != nil {
		return result, err
	}
	store, err := mariadb.Open(ctx, strings.TrimSpace(target.Database.DSN))
	if err != nil {
		return result, err
	}
	defer store.DB.Close()
	if err := store.CheckSchema(ctx); err != nil {
		return result, err
	}
	lease, err := store.OpenRuntime(ctx)
	if err != nil {
		return result, errors.New("restore requires the target service to be stopped")
	}
	defer lease.Close()
	var active int
	if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM runs WHERE status IN ('queued','running','waiting_input')").Scan(&active); err != nil {
		return result, err
	}
	if active != 0 {
		return result, errors.New("restore requires a quiescent backup with no queued, running, or waiting runs")
	}
	rows, err := store.DB.QueryContext(ctx, "SELECT space_id,secret_binding_id,key_id,ciphertext FROM model_configs")
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var space, id, key string
		var ciphertext []byte
		if err = rows.Scan(&space, &id, &key, &ciphertext); err == nil {
			plain, err := cipher.Open(space, id, key, ciphertext)
			clear(plain)
			if err != nil {
				rows.Close()
				return result, errors.New("restore master key cannot decrypt all model keys")
			}
		}
		if err != nil {
			rows.Close()
			return result, err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	copyObject := func(ctx context.Context, o storage.Object) (storage.Object, error) {
		if err := lease.Check(ctx); err != nil {
			return o, err
		}
		if !storage.ValidShortID(o.SpaceID) || !storage.ValidID(o.ID) || o.Size < 0 ||
			(storage.UsesContentObjectLimit(o.Kind) && o.Size > storage.MaxContentObjectBytes) {
			return o, storage.ErrIntegrity
		}
		if strings.HasPrefix(o.Key, toPrefix+o.SpaceID+"/") && o.URI == to.URI(o.Key) {
			r, err := to.Open(ctx, o.Key, o.VersionID)
			if err != nil {
				return o, err
			}
			defer r.Close()
			return o, checkObject(ctx, r, o, io.Discard)
		}
		next := o
		next.Key = toPrefix + strings.TrimPrefix(o.Key, fromPrefix)
		next.URI = to.URI(next.Key)
		next.VersionID = ""
		next.ETag = ""
		// A retained backup may live in another bucket. Its keys and bytes must
		// match the original index; original version IDs apply only in the
		// original bucket. A backup copy is verified by size/hash instead.
		location, validURI := strings.CutPrefix(o.URI, "tos://")
		bucket, logicalKey, hasKey := strings.Cut(location, "/")
		if !strings.HasPrefix(o.Key, fromPrefix+o.SpaceID+"/") || !validURI || !hasKey || bucket == "" || logicalKey != o.Key {
			return o, errors.New("object is outside the declared source namespace")
		}
		sourceVersion := o.VersionID
		if o.URI != from.URI(o.Key) {
			sourceVersion = ""
		}
		r, err := from.Open(ctx, o.Key, sourceVersion)
		if err != nil {
			return o, err
		}
		file, err := os.CreateTemp("", "mass-restore-*")
		if err != nil {
			r.Close()
			return o, err
		}
		defer os.Remove(file.Name())
		defer file.Close()
		err = checkObject(ctx, r, o, file)
		r.Close()
		if err != nil {
			return o, err
		}
		if _, err = file.Seek(0, 0); err != nil {
			return o, err
		}
		info, putErr := to.PutNew(ctx, next.Key, storage.ContextReader{Context: ctx, Reader: file}, o.Size, o.MediaType)
		// Read-back resolves a lost acknowledgment or an immutable retry; mismatched
		// existing bytes fail before any database location is changed.
		verified, err := to.Open(ctx, next.Key, "")
		if err != nil {
			return o, errors.Join(putErr, err)
		}
		err = checkObject(ctx, verified, next, io.Discard)
		verified.Close()
		if err != nil {
			return o, err
		}
		next.ETag, next.VersionID = info.ETag, info.VersionID
		return next, nil
	}
	catalog := &archive.Catalog{Blobs: from, Prefix: source.TOS.Prefix}
	runtime := &archive.Runtime{Log: &sessionlog.Store{Blobs: from, Prefix: source.TOS.Prefix}}
	rows, err = store.DB.QueryContext(ctx, "SELECT id FROM spaces ORDER BY id")
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return result, err
		}
		count, err := catalog.CopyCatalog(ctx, to, target.TOS.Prefix, id, copyObject)
		if err != nil {
			rows.Close()
			return result, err
		}
		result.Relocated += count
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	rows, err = store.DB.QueryContext(ctx, "SELECT space_id,id FROM sessions ORDER BY space_id,id")
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var space, id string
		if err = rows.Scan(&space, &id); err != nil {
			return result, err
		}
		count, err := runtime.CopySession(ctx, to, target.TOS.Prefix, space, id, copyObject)
		if err != nil {
			return result, err
		}
		result.Relocated += count
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	evalRows, err := store.DB.QueryContext(ctx, "SELECT space_id,cases FROM evaluation_datasets ORDER BY space_id,id,version")
	if err != nil {
		return result, err
	}
	defer evalRows.Close()
	copiedEvalImages := map[string]struct{}{}
	for evalRows.Next() {
		var space string
		var raw []byte
		if err = evalRows.Scan(&space, &raw); err != nil {
			return result, err
		}
		var cases []evaluation.Case
		if err = json.Unmarshal(raw, &cases); err != nil {
			return result, err
		}
		for _, c := range cases {
			for _, turn := range c.Turns {
				for _, part := range turn.Content {
					if part.Type != "image_url" || part.ImageURL == nil {
						continue
					}
					imgSpace, filename, mediaType, ok := evaluation.ParseSpaceImageURL(part.ImageURL.URL)
					if !ok || imgSpace != space {
						continue
					}
					srcKey := evaluation.ImageObjectKey(source.TOS.Prefix, space, filename)
					if _, seen := copiedEvalImages[srcKey]; seen {
						continue
					}
					copiedEvalImages[srcKey] = struct{}{}
					if err := lease.Check(ctx); err != nil {
						return result, err
					}
					r, err := from.Open(ctx, srcKey, "")
					if err != nil {
						return result, err
					}
					data, readErr := io.ReadAll(io.LimitReader(r, run.MaxImageUploadBytes+1))
					closeErr := r.Close()
					if readErr != nil || closeErr != nil || len(data) == 0 || int64(len(data)) > run.MaxImageUploadBytes {
						return result, errors.Join(readErr, closeErr, storage.ErrIntegrity)
					}
					dstKey := evaluation.ImageObjectKey(target.TOS.Prefix, space, filename)
					sum := sha256.Sum256(data)
					digest := hex.EncodeToString(sum[:])
					_, putErr := to.PutNew(ctx, dstKey, bytes.NewReader(data), int64(len(data)), mediaType)
					verified, openErr := to.Open(ctx, dstKey, "")
					if openErr != nil {
						return result, errors.Join(putErr, openErr)
					}
					checkErr := checkObject(ctx, verified, storage.Object{Size: int64(len(data)), SHA256: digest}, io.Discard)
					verified.Close()
					if checkErr != nil {
						return result, checkErr
					}
					result.Relocated++
				}
			}
		}
	}
	return result, evalRows.Err()
}

func checkObject(ctx context.Context, r io.Reader, o storage.Object, destination io.Writer) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(storage.ContextReader{Context: ctx, Reader: r}, o.Size+1))
	if err != nil {
		return err
	}
	if n != o.Size || hex.EncodeToString(hash.Sum(nil)) != o.SHA256 {
		return storage.ErrIntegrity
	}
	return nil
}
