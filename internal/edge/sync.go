package edge

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Edge sync moves KV buckets between this site's JetStream domain and the hub.
// twin.go says why each direction uses the mechanism it does.
//
//	mirror  hub -> edge. Server-maintained; the agent only declares it. Reads
//	        keep serving last-known values while the link is down.
//	relay   edge -> hub. The agent watches the local bucket and publishes each
//	        change up, retrying what fails.
//
// A bucket belongs to exactly one direction (config.validateSyncConfig).

// Bucket is one declared sync entry. There is no field for a different name at
// the far end: the console and the rule engine read one bucket name for the whole
// organization.
type Bucket struct {
	Name string

	// Keys optionally narrows the entry to a key pattern — `line-a.>`, never
	// `$KV.recipes.line-a.>`. Empty means the whole bucket. Both directions
	// spell it the same way; this package builds the subject a mirror needs.
	Keys string
}

// direction is which way an entry flows, and is a metric label.
const (
	directionMirror = "mirror"
	directionRelay  = "relay"
)

// entry is a declared Bucket plus what only this package knows about it.
type entry struct {
	Bucket
	direction string

	// preset marks the two twin buckets. Only they may create their hub-side
	// bucket; see hubBucket.
	preset bool
}

// plan returns every entry this agent should wire up, preset first.
func plan(cfg *Config) []entry {
	var out []entry
	if cfg.TwinEnabled {
		out = append(out,
			entry{Bucket: Bucket{Name: twinDesiredBucket}, direction: directionMirror, preset: true},
			entry{Bucket: Bucket{Name: twinBucket}, direction: directionRelay, preset: true},
		)
	}
	for _, b := range cfg.Mirrors {
		out = append(out, entry{Bucket: b, direction: directionMirror})
	}
	for _, b := range cfg.Relays {
		out = append(out, entry{Bucket: b, direction: directionRelay})
	}
	return out
}

// kvFilterSubject turns a key pattern into the subject a KV bucket stores it
// under. A key K in bucket B lives at `$KV.B.K`, so this is the whole
// translation — and the reason config takes keys rather than subjects, so an
// operator writes the same thing in both directions.
func kvFilterSubject(bucket, keys string) string {
	return fmt.Sprintf("$KV.%s.%s", bucket, keys)
}

// syncRetryInterval is how often a bucket that could not be wired up is tried
// again. A var so tests can shrink it. Not a config key: no deployment needs a
// different number.
var syncRetryInterval = 60 * time.Second

// startSync wires up every declared bucket, starts the relays, and keeps
// retrying whatever would not come up.
//
// Best-effort: a bucket that cannot be brought up is logged, reported as down and
// skipped. The retry matters because the ordinary order is to install the gateway
// first and create the hub bucket after.
func startSync(ctx context.Context, nc *nats.Conn, cfg *Config, st *state) {
	entries := plan(cfg)
	if len(entries) == 0 {
		return
	}

	if cfg.HubDomain == "" {
		// Unreachable through normal startup: config refuses sync without
		// platform auth, and the platform is what supplies this. It stays as a
		// guard because the value arrives over the network and an empty string
		// would otherwise be addressed as a domain.
		failAll(st, entries, "the hub's JetStream domain is unknown; run `agent -leaf-config` to fetch it")
		return
	}

	localJS, err := jetstream.New(nc)
	if err != nil {
		failAll(st, entries, "local JetStream: %v", err)
		return
	}
	// The relay's writes are asynchronous, and nats.go gives those no timeout
	// unless asked: see relayAckTimeout.
	hubJS, err := jetstream.NewWithDomain(nc, cfg.HubDomain, jetstream.WithPublishAsyncTimeout(relayAckTimeout))
	if err != nil {
		failAll(st, entries, "JetStream on hub domain %q: %v", cfg.HubDomain, err)
		return
	}

	// A leaf sharing the hub's domain has nothing to sync: one set of buckets
	// serves both, and mirroring a bucket onto itself would be a configuration
	// loop. Nothing is registered for it, so the check reports "no buckets
	// declared" rather than a fleet of red rows — this is a deployment where
	// sync is unnecessary, not one where it is broken.
	if info, err := localJS.AccountInfo(ctx); err == nil && info.Domain == cfg.HubDomain {
		log.Printf("edge: local JetStream domain is the hub's (%q); sync not needed", cfg.HubDomain)
		return
	}

	// Registered before anything else can fail, so a bucket that never comes up
	// is visibly down rather than absent. An entry missing from /metrics looks
	// exactly like an agent that was never asked to sync it.
	pending := make([]wiring, 0, len(entries))
	for _, e := range entries {
		pending = append(pending, wiring{entry: e, handle: st.registerSync(e.Name, e.direction)})
	}

	wireDown(ctx, localJS, hubJS, cfg, st, pending)
	go retryWiring(ctx, localJS, hubJS, cfg, st, pending)
}

// wiring pairs a declared entry with the status row the checks and the
// collector read, so the retry loop can find both.
type wiring struct {
	entry  entry
	handle *syncEntry
}

// wireDown attempts every entry that is not currently up.
//
// It MUST skip the ones that are up. A second startRelay would open a second
// watcher on the same bucket and double the hub's write rate for ever, silently.
func wireDown(ctx context.Context, localJS, hubJS jetstream.JetStream, cfg *Config, st *state, ws []wiring) {
	for _, w := range ws {
		if st.syncIsUp(w.handle) {
			continue
		}

		var err error
		switch w.entry.direction {
		case directionMirror:
			err = ensureMirror(ctx, localJS, hubJS, w.entry, cfg.HubDomain)
		case directionRelay:
			h := w.handle
			err = startRelay(ctx, localJS, hubJS, w.entry, cfg.HubDomain, func(p int) { st.setSyncPending(h, p) })
		}

		if err != nil {
			markDown(st, w.handle, w.entry, "%v", err)
			continue
		}
		st.setSyncUp(w.handle, true, "")
	}
}

// retryWiring re-attempts the entries that are down. It does not notice a hub
// bucket deleted under an entry that is up, and need not: a mirror recovers when
// its source is recreated (nats-server 2.15), and a relay retries its writes.
func retryWiring(ctx context.Context, localJS, hubJS jetstream.JetStream, cfg *Config, st *state, ws []wiring) {
	ticker := time.NewTicker(syncRetryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			wireDown(ctx, localJS, hubJS, cfg, st, ws)
		}
	}
}

// failAll registers every entry as down with the same reason, for the failures
// that stop any of them from being attempted.
func failAll(st *state, entries []entry, format string, args ...any) {
	for _, e := range entries {
		markDown(st, st.registerSync(e.Name, e.direction), e, format, args...)
	}
}

// markDown records an entry as not syncing. It logs only when the reason has
// changed, because wireDown runs every minute.
func markDown(st *state, h *syncEntry, e entry, format string, args ...any) {
	detail := fmt.Sprintf(format, args...)
	if st.shouldLogDown(h, detail) {
		log.Printf("⚠️ edge: sync %s %q not syncing: %s", e.direction, e.Name, detail)
	}
	st.setSyncUp(h, false, detail)
}

// hubBucket opens the far end of an entry, and is the ONE place that decides
// whether the agent may create a bucket at the hub.
//
// A preset entry may: the platform knows its name and shape. A user-declared one
// may not, because a typo in one site's YAML would create a bucket everyone
// shares.
//
// **Both directions must come through here.** JetStream cannot validate a
// cross-domain mirror source at creation, so a mirror of a hub bucket that does
// not exist is accepted, reports healthy, and receives nothing for ever.
func hubBucket(ctx context.Context, hubJS jetstream.JetStream, e entry) (jetstream.KeyValue, error) {
	if e.preset {
		kv, err := openOrCreateKV(ctx, hubJS, bucketConfig(e.Name, description(e)))
		if err != nil {
			return nil, fmt.Errorf("hub bucket: %w", err)
		}
		return kv, nil
	}

	kv, err := hubJS.KeyValue(ctx, e.Name)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, errors.New("hub bucket: no such bucket at the hub; create it there first " +
			"(an agent does not create shared hub buckets from a site's config)")
	}
	if err != nil {
		return nil, fmt.Errorf("hub bucket: %w", err)
	}
	return kv, nil
}

// ensureMirror creates the local bucket as a mirror of the hub's, if it is
// absent. A mirror is configured entirely on the receiving side, so sites cannot
// race each other.
//
// An existing bucket that disagrees is reported as down, never repaired: these
// buckets are shared, and recreating one would destroy data.
//
// The hub side is checked first, on every attempt: a local mirror is empty when
// the bucket it mirrors is not there.
func ensureMirror(ctx context.Context, localJS, hubJS jetstream.JetStream, e entry, hubDomain string) error {
	if _, err := hubBucket(ctx, hubJS, e); err != nil {
		return err
	}

	want := mirrorSource(e, hubDomain)

	if _, err := localJS.KeyValue(ctx, e.Name); err == nil {
		s, serr := localJS.Stream(ctx, "KV_"+e.Name)
		if serr != nil {
			return fmt.Errorf("bucket exists but its stream could not be read: %w", serr)
		}
		got := s.CachedInfo().Config.Mirror
		switch {
		case got == nil:
			return errors.New("bucket exists locally but is not a mirror of the hub's, " +
				"so nothing will arrive in it; delete it to have the agent recreate it")
		case got.FilterSubject != want.FilterSubject:
			// A mirror block cannot be updated on an existing stream
			// (JSStreamMirrorNotUpdatableErr), which is why the filter has to be
			// right the first time and why this can only be reported.
			return fmt.Errorf("bucket exists as a mirror filtered on %q but %q is declared; "+
				"a mirror cannot be updated in place, so delete the bucket to have the agent recreate it",
				got.FilterSubject, want.FilterSubject)
		}
		return nil
	} else if !errors.Is(err, jetstream.ErrBucketNotFound) {
		return err
	}

	cfg := bucketConfig(e.Name, description(e))
	cfg.Mirror = want
	if _, err := localJS.CreateKeyValue(ctx, cfg); err != nil {
		return err
	}

	if e.Keys == "" {
		log.Printf("edge: %q mirrored from hub domain %q", e.Name, hubDomain)
	} else {
		log.Printf("edge: %q mirrored from hub domain %q, keys %q", e.Name, hubDomain, e.Keys)
	}
	return nil
}

// mirrorSource is the one place a declared entry becomes a JetStream mirror.
//
// FilterSubject rather than SubjectTransforms: this is a filter with no
// transform, the bucket keeps the same name and the same keys at both ends, and
// an identity transform would be a more elaborate way to say the same thing.
func mirrorSource(e entry, hubDomain string) *jetstream.StreamSource {
	src := &jetstream.StreamSource{
		Name:   "KV_" + e.Name,
		Domain: hubDomain,
	}
	if e.Keys != "" {
		src.FilterSubject = kvFilterSubject(e.Name, e.Keys)
	}
	return src
}

// description is what a bucket this agent creates says about itself to anyone
// reading `nats kv ls`. The preset keeps the wording the console uses.
func description(e entry) string {
	switch {
	case e.preset && e.direction == directionMirror:
		return "Digital twin: desired state (written by operators)"
	case e.preset:
		return "Digital twin: reported state (written at the edge)"
	case e.direction == directionMirror:
		return "Mirrored from the hub by the agent"
	default:
		return "Relayed to the hub by the agent"
	}
}

// startRelay opens both ends of an upstream entry and starts its pump. The hub
// side must already exist unless this is a preset entry; see hubBucket.
func startRelay(ctx context.Context, localJS, hubJS jetstream.JetStream, e entry, hubDomain string, report func(pending int)) error {
	hub, err := hubBucket(ctx, hubJS, e)
	if err != nil {
		return err
	}

	local, err := openOrCreateKV(ctx, localJS, bucketConfig(e.Name, description(e)))
	if err != nil {
		return fmt.Errorf("local bucket: %w", err)
	}

	r := &relay{src: local, dst: newHubKV(hub, hubJS, hubDomain), keys: e.Keys, report: report}

	log.Printf("edge: relaying %q edge → hub, keys %q", e.Name, r.watchKeys())
	go r.supervise(ctx)
	return nil
}
