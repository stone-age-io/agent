// Package health is the readiness-check engine behind the agent /ready endpoint.
//
// The platform repo has its own copy, on purpose: two small copies are cheaper
// than a shared module, and the two processes check different things.
//
// Checks are about the things that are silently wrong, not about liveness. Each
// must be answerable first-hand by the process running it. Never give the Control
// Plane a credential inside an organization's account to "improve" a check: that
// would make the credential issuer a participant in every tenant's bus.
package health

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// State is a single check's verdict. Only Fail makes the process unready.
//
//   - Warn is running-but-misconfigured: it works today and a human should still
//     fix it.
//   - Skipped is "this check does not apply here". Reporting it as OK would claim
//     a check ran when nothing was examined.
type State string

const (
	StateOK      State = "ok"
	StateWarn    State = "warn"
	StateFail    State = "fail"
	StateSkipped State = "skipped"
)

// severity orders states so a report can take the worst one. Skipped ranks
// below OK: it is the absence of an answer, never a better one.
func (s State) severity() int {
	switch s {
	case StateFail:
		return 3
	case StateWarn:
		return 2
	case StateOK:
		return 1
	default:
		return 0
	}
}

// Result is one check's outcome.
//
// Every Warn and Fail should carry a Fix: the reader has just deployed the binary
// and needs the next step, not only the diagnosis.
type Result struct {
	Name   string `json:"name"`
	State  State  `json:"state"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
	// Took is how long this check ran, filled in by Registry.Run.
	Took string `json:"took,omitempty"`
}

// OK, Warn, Fail and Skip build results. The name is supplied by the registry,
// so a check function never has to repeat it.
func OK(detail string) Result   { return Result{State: StateOK, Detail: detail} }
func Skip(detail string) Result { return Result{State: StateSkipped, Detail: detail} }

func Warn(detail, fix string) Result {
	return Result{State: StateWarn, Detail: detail, Fix: fix}
}

func Fail(detail, fix string) Result {
	return Result{State: StateFail, Detail: detail, Fix: fix}
}

// Func is a single check. It must respect ctx: Registry.Run gives every check a
// deadline, and a check that ignores it can hang a readiness probe until the
// orchestrator restarts a perfectly healthy container.
type Func func(ctx context.Context) Result

// Registry holds the checks a process runs. The zero value is usable.
type Registry struct {
	mu     sync.Mutex
	names  []string
	checks map[string]Func
}

// Register adds a check. Registering the same name twice replaces the first —
// last writer wins rather than silently running two checks under one label,
// which would make the metric series ambiguous.
func (r *Registry) Register(name string, fn Func) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checks == nil {
		r.checks = make(map[string]Func)
	}
	if _, dup := r.checks[name]; !dup {
		r.names = append(r.names, name)
	}
	r.checks[name] = fn
}

// Report is the whole answer: one Result per registered check, plus the summary
// fields a probe or a human reads first.
type Report struct {
	// Ready is false if and only if some check failed. Warnings do not make a
	// deployment unready — see State.
	Ready bool `json:"ready"`
	// State is the worst state across all checks, so a caller can tell "ready,
	// but you should look at this" from "ready, nothing to report".
	State   State     `json:"state"`
	Version string    `json:"version"`
	Uptime  string    `json:"uptime"`
	Took    string    `json:"took"`
	Checked time.Time `json:"checked"`
	Checks  []Result  `json:"checks"`
}

// Run executes every registered check concurrently and assembles a Report.
//
// Each check gets the caller's context; use a deadline on it. A panicking check is
// reported as a failure rather than taking the process down.
func (r *Registry) Run(ctx context.Context, version string, uptime time.Duration) *Report {
	r.mu.Lock()
	names := append([]string(nil), r.names...)
	checks := make(map[string]Func, len(r.checks))
	for k, v := range r.checks {
		checks[k] = v
	}
	r.mu.Unlock()

	started := time.Now()
	results := make([]Result, len(names))

	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string, fn Func) {
			defer wg.Done()
			checkStart := time.Now()
			res := runSafely(ctx, fn)
			res.Name = name
			res.Took = time.Since(checkStart).Round(time.Millisecond).String()
			results[i] = res
		}(i, name, checks[name])
	}
	wg.Wait()

	// Sorted by name so the JSON body and the scrape output are stable between
	// calls; an operator diffing two readiness responses should see only what
	// actually changed.
	sort.Slice(results, func(i, j int) bool { return results[i].Name < results[j].Name })

	// The worst state PRESENT, seeded from the first result rather than from a
	// hardcoded StateOK. Seeding it at OK silently floors the answer: skipped
	// ranks below OK, so a report in which every check skipped would come back
	// "ok" — claiming a clean bill of health for a set of checks not one of
	// which ran. An empty registry is the only case that is genuinely OK.
	worst := StateOK
	if len(results) > 0 {
		worst = results[0].State
	}
	ready := true
	for _, res := range results {
		if res.State.severity() > worst.severity() {
			worst = res.State
		}
		if res.State == StateFail {
			ready = false
		}
	}

	return &Report{
		Ready:   ready,
		State:   worst,
		Version: version,
		Uptime:  uptime.Round(time.Second).String(),
		Checked: started.UTC(),
		Took:    time.Since(started).Round(time.Millisecond).String(),
		Checks:  results,
	}
}

// runSafely turns a panic inside a check into a failed result.
func runSafely(ctx context.Context, fn Func) (res Result) {
	defer func() {
		if p := recover(); p != nil {
			res = Fail(
				fmt.Sprintf("check panicked: %v", p),
				"This is a bug in the check itself, not necessarily in the thing it inspects. Please report it.",
			)
		}
	}()
	if fn == nil {
		return Skip("no check registered")
	}
	return fn(ctx)
}
