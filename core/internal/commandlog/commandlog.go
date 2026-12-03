// Package commandlog records every command with its outcome, accepted or
// rejected. A row is written once, complete, in the transaction that decides
// the command, so the log is also the idempotency store.
package commandlog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/jackc/pgx/v5"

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

func Get(ctx context.Context, db store.DBTX, key string) (e Entry, found bool, err error) {
	e, err = store.New(db).Get(ctx, key)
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
