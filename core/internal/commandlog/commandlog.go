// Package commandlog records every command with its outcome, accepted or
// rejected. A row is written once, complete, in the transaction that decides
// the command, and kept. Which command a key answers with is in the key
// store, which is dropped by day (ch. 10).
package commandlog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/commandlog/store"
	"github.com/raphi011/cbs/platform/id"
)

type (
	Entry = store.CommandLog
	New   = store.InsertParams
)

// Lock serialises the commands of one idempotency key until the transaction
// ends.
func Lock(ctx context.Context, db store.DBTX, tenantID id.ID, key string) error {
	return store.New(db).Lock(ctx, store.LockParams{TenantID: tenantID, IdempotencyKey: key})
}

// OfKey returns the command the key answers with, among the keys received
// since then: the id of its log row or, until it has an outcome, of its
// intent.
func OfKey(ctx context.Context, db store.DBTX, key string, since time.Time) (commandID id.ID, found bool, err error) {
	commandID, err = store.New(db).OfKey(ctx, store.OfKeyParams{IdempotencyKey: key, Since: pgtype.Timestamptz{Time: since, Valid: true}})
	if errors.Is(err, pgx.ErrNoRows) {
		return commandID, false, nil
	}
	return commandID, err == nil, err
}

// InsertKey makes the key answer with the command from now on.
func InsertKey(ctx context.Context, db store.DBTX, tenantID id.ID, key string, received time.Time, commandID id.ID) error {
	return store.New(db).InsertKey(ctx, store.InsertKeyParams{
		TenantID: tenantID, IdempotencyKey: key, ReceivedAt: pgtype.Timestamptz{Time: received, Valid: true}, CommandID: commandID,
	})
}

func Get(ctx context.Context, db store.DBTX, commandID id.ID) (e Entry, found bool, err error) {
	e, err = store.New(db).Get(ctx, commandID)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, nil
	}
	return e, err == nil, err
}

func Insert(ctx context.Context, db store.DBTX, e New) error { return store.New(db).Insert(ctx, e) }

// Hash is the request hash of a command: SHA-256 over the command type and
// the payload fields in the order of the .proto file, each as its length
// (4 bytes, big-endian) and its bytes. Written by hand, because Protobuf
// bytes are not canonical across library versions. CommandMeta is not part
// of the payload.
func Hash(commandType string, fields ...string) []byte {
	h := sha256.New()
	for _, f := range append([]string{"cbs.core.request", commandType}, fields...) {
		h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(f))))
		h.Write([]byte(f))
	}
	return h.Sum(nil)
}
