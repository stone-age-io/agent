package edge

import (
	"context"
	"errors"

	"github.com/nats-io/nats.go/jetstream"
)

// openOrCreateKV returns an existing bucket untouched, creating it from cfg only
// if it is absent.
//
// Do NOT use CreateOrUpdateKeyValue: operators and the console create and tune
// these buckets too, and it would silently revert their settings on every start.
func openOrCreateKV(ctx context.Context, js jetstream.JetStream, cfg jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	kv, err := js.KeyValue(ctx, cfg.Bucket)
	if err == nil {
		return kv, nil
	}
	if !errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, err
	}
	return js.CreateKeyValue(ctx, cfg)
}
