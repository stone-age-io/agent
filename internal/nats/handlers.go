package nats

import (
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/nats-io/nats.go/micro"
	"github.com/stone-age-io/agent/internal/config"
	"github.com/stone-age-io/agent/internal/health"
	"github.com/stone-age-io/agent/internal/nebula"
	"github.com/stone-age-io/agent/internal/tasks"
	"github.com/stone-age-io/agent/internal/utils"
	"go.uber.org/zap"
)

// CredsRotator re-mints this agent's NATS credential on the platform and writes
// the result, reporting whether the credential on disk changed.
//
// Declared here rather than imported so this package stays clear of the
// platform's HTTP concerns. Implemented by *platform.Client.
type CredsRotator interface {
	Rotate() (bool, error)
}

// HealthReporter is the agent's readiness prober, as the health command needs it.
// Implemented by *observe.Server.
type HealthReporter interface {
	Report() *health.Report
}

// LeafRefresher runs one leaf preload refresh: re-read the leaf config from the
// platform and, if the generated nats-leaf.conf would change, rewrite it and
// reload the leaf. Implemented by *edge.LeafRefresher.
//
// Declared here rather than imported for the same reason as CredsRotator.
type LeafRefresher interface {
	Refresh() (changed, reloaded bool, err error)
}

// CommandHandlers manages all command subscriptions and handlers
type CommandHandlers struct {
	logger        *zap.Logger
	config        *config.Config
	code          string
	subjectPrefix string
	version       string
	taskExecutor  *tasks.Executor
	natsClient    *Client
	credsRotator  CredsRotator     // nil unless this agent gets its credentials from the platform
	nebulaCtl     NebulaController // nil unless the embedded overlay is enabled
	leafRefresher LeafRefresher    // nil unless a generated nats-leaf.conf sits beside the creds
	reporter      HealthReporter   // the readiness registry, shared with /ready
}

// NebulaController is the embedded Nebula overlay, as the command handlers need
// it. Implemented by *nebula.Manager.
//
// There is deliberately no Stop: it would sever the channel the command arrived on
// whenever NATS rides the mesh, and nothing could turn it back on.
type NebulaController interface {
	Sync() (bool, error)
	Restart() error
	Health() *nebula.Health
}

// NewCommandHandlers creates a new command handler manager. credsRotator,
// nebulaCtl and leafRefresher may be nil; their commands then answer that they are
// not available on this agent. reporter supplies the report cmd.health carries.
func NewCommandHandlers(logger *zap.Logger, cfg *config.Config, executor *tasks.Executor, natsClient *Client, version string, credsRotator CredsRotator, nebulaCtl NebulaController, leafRefresher LeafRefresher, reporter HealthReporter) *CommandHandlers {
	return &CommandHandlers{
		logger:        logger,
		config:        cfg,
		code:          cfg.Code,
		subjectPrefix: cfg.SubjectPrefix,
		version:       version,
		taskExecutor:  executor,
		natsClient:    natsClient,
		credsRotator:  credsRotator,
		nebulaCtl:     nebulaCtl,
		leafRefresher: leafRefresher,
		reporter:      reporter,
	}
}

// ServiceName is the NATS micro service every agent registers as. It is a
// constant, not config, because sharing it is the point: one request to
// $SRV.PING.stone-agent is answered by every agent in the account. The prefix
// keeps another vendor's "agent" out of that list.
const ServiceName = "stone-agent"

// Error codes for the Nats-Service-Error-Code header. Two, deliberately: 400 when
// the handler refused the request itself (unparseable, an unknown action, a
// feature this agent does not have), 500 for an error from whatever did the
// work. Telling those two apart is worth a header; finer codes would need error
// types threaded through the executor, and nothing reads them.
const (
	codeBadRequest = "400"
	codeInternal   = "500"
)

// Register makes the command subjects the endpoints of one NATS micro service.
// The library adds $SRV.PING, $SRV.INFO and $SRV.STATS, which list every agent in
// the account with its code, location and OS, and per-command counts.
//
// The queue group is OFF: two agents misconfigured with the same code both act on
// a command, and $SRV.PING shows both.
//
// A credential without the $SRV subjects is refused discovery and nothing else.
//
// Every command is registered whether or not this agent can carry it out, so that
// it answers with a reason instead of timing out.
func (h *CommandHandlers) Register() error {
	svc, err := micro.AddService(h.natsClient.conn, micro.Config{
		Name:               ServiceName,
		Version:            serviceVersion(h.version),
		Description:        "Stone Age agent commands",
		Metadata:           serviceMetadata(h.code, h.config.Location, tasks.Hostname()),
		QueueGroupDisabled: true,
	})
	if err != nil {
		return fmt.Errorf("failed to register the %s service: %w", ServiceName, err)
	}

	commands := svc.AddGroup(fmt.Sprintf("%s.%s.cmd", h.subjectPrefix, h.code))
	for _, e := range []struct {
		name    string
		handler micro.HandlerFunc
	}{
		{"ping", h.handlePing},
		{"service", h.handleServiceControl},
		{"logs", h.handleLogFetch},
		{"exec", h.handleCustomExec},
		{"health", h.handleHealth},
		{"rotate_creds", h.handleRotateCreds},
		{"nebula", h.handleNebula},
		{"leaf_refresh", h.handleLeafRefresh},
	} {
		if err := commands.AddEndpoint(e.name, h.handleWithRecovery(e.name, e.handler)); err != nil {
			return fmt.Errorf("failed to add the %s command: %w", e.name, err)
		}
	}

	info := svc.Info()
	h.logger.Info("Registered command service",
		zap.String("service", info.Name),
		zap.String("version", info.Version),
		zap.String("id", info.ID),
		zap.String("subjects", fmt.Sprintf("%s.%s.cmd.>", h.subjectPrefix, h.code)))
	return nil
}

// serviceMetadata is what $SRV.PING and $SRV.INFO say about this agent. It is
// fixed at registration, so a renamed host shows its new name here only after a
// restart. An unknown hostname is left out.
func serviceMetadata(code, location, hostname string) map[string]string {
	md := map[string]string{
		"code":     code,
		"location": location,
		"os":       runtime.GOOS,
	}
	if hostname != "" {
		md["hostname"] = hostname
	}
	return md
}

// semverPattern is the regular expression semver.org publishes, which is also
// the one micro validates a service version against.
var semverPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

// serviceVersion is the build version in the form micro accepts. AddService
// refuses a version that is not semver, and an unreleased build is stamped "dev".
// A leading "v" is dropped, and anything else that is not semver becomes
// 0.0.0-dev. cmd.health carries the stamp as built.
func serviceVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	if semverPattern.MatchString(v) {
		return v
	}
	return "0.0.0-dev"
}

// handleWithRecovery wraps a command handler with panic recovery, so a panic in
// one command answers that command with an error instead of crashing the agent.
// micro does not recover a handler's panics itself.
func (h *CommandHandlers) handleWithRecovery(name string, handler micro.HandlerFunc) micro.HandlerFunc {
	return func(req micro.Request) {
		defer func() {
			if r := recover(); r != nil {
				h.logger.Error("Panic recovered in command handler",
					zap.String("handler", name),
					zap.String("subject", req.Subject()),
					zap.Any("panic", r),
					zap.String("stack", string(debug.Stack())))

				h.respondError(req, codeInternal, fmt.Sprintf("Internal error: handler panicked: %v", r))
			}
		}()

		handler(req)
	}
}

// Response structures

type pingResponse struct {
	Status string `json:"status"`
	TS     string `json:"ts"`
}

type serviceControlRequest struct {
	Action      string `json:"action"` // start, stop, restart or status
	ServiceName string `json:"service_name"`
}

type serviceControlResponse struct {
	Status      string `json:"status"`
	ServiceName string `json:"service_name,omitempty"`
	Action      string `json:"action,omitempty"`
	Result      string `json:"result,omitempty"`

	// ServiceStatus answers the status action, in the service_check
	// telemetry's words (Running, Stopped, NotInstalled, ...). Absent for the
	// control actions.
	ServiceStatus string `json:"service_status,omitempty"`

	Error string `json:"error,omitempty"`
	TS    string `json:"ts"`
}

type logFetchRequest struct {
	LogPath string `json:"log_path"`
	Lines   int    `json:"lines"`
}

type logFetchResponse struct {
	Status     string   `json:"status"`
	LogPath    string   `json:"log_path,omitempty"`
	Lines      []string `json:"lines,omitempty"`
	TotalLines int      `json:"total_lines,omitempty"`
	Error      string   `json:"error,omitempty"`
	TS         string   `json:"ts"`
}

type customExecRequest struct {
	Command string `json:"command"`
}

// customExecResponse is built by execResponse, for every outcome.
type customExecResponse struct {
	Status  string          `json:"status"`
	Command string          `json:"command,omitempty"`
	Output  json.RawMessage `json:"output,omitempty"`

	// ExitCode is present exactly when the command ran, 0 included. Absent
	// means it never started: refused, not found, or killed by the timeout.
	ExitCode *int `json:"exit_code,omitempty"`

	Error string `json:"error,omitempty"`
	TS    string `json:"ts"`
}

// Enhanced health response structures
type healthResponse struct {
	Status string `json:"status"` // "healthy", "degraded", "unhealthy"
	TS     string `json:"ts"`

	// Hostname is what the box calls itself, beside config.code, the identity
	// it was given: the pair answers "which machine replied under this code".
	// Absent when the OS would not say. See tasks.Hostname.
	Hostname string `json:"hostname,omitempty"`

	Agent  *tasks.AgentMetrics      `json:"agent"`
	NATS   *NATSHealth              `json:"nats"`
	Tasks  *tasks.TaskHealthMetrics `json:"tasks"`
	Config *ConfigInfo              `json:"config"`
	OS     *tasks.OSInfo            `json:"os"` // Operating system information

	// Nebula is absent unless the embedded overlay is enabled, so an agent
	// without it emits exactly the response it did before the feature existed.
	Nebula *nebula.Health `json:"nebula,omitempty"`

	// Checks is the readiness report: the same one /ready serves.
	//
	// To add a fact to cmd.health, register a check. That also puts it on /ready
	// and in agent_check_state. This is why there is no `edge` block here.
	//
	// It can be up to one probe interval old; Checked carries the timestamp.
	Checks *health.Report `json:"checks,omitempty"`
}

type NATSHealth struct {
	Connected bool `json:"connected"`

	// JetStream reports whether the last check against the connected server found
	// JetStream usable. False while disconnected.
	JetStream bool `json:"jetstream"`

	ServerURL  string `json:"server_url,omitempty"`
	ServerID   string `json:"server_id,omitempty"`
	Reconnects uint64 `json:"reconnects"`
	InMsgs     uint64 `json:"in_msgs"`
	OutMsgs    uint64 `json:"out_msgs"`
	InBytes    uint64 `json:"in_bytes"`
	OutBytes   uint64 `json:"out_bytes"`
}

// ConfigInfo is the part of the configuration worth answering questions about
// remotely.
//
// The three allowlists are here because a "not allowed" reply cannot otherwise be
// diagnosed without shell access. They are not secrets.
//
// This is deliberately NOT a general config dump: that needs a redaction policy
// for every field added later, and one miss leaks a credential.
type ConfigInfo struct {
	Code          string   `json:"code"`
	Location      string   `json:"location"`
	SubjectPrefix string   `json:"subject_prefix"`
	Version       string   `json:"version"`
	EnabledTasks  []string `json:"enabled_tasks"`

	AllowedCommands []string `json:"allowed_commands"`
	AllowedServices []string `json:"allowed_services"`
	AllowedLogPaths []string `json:"allowed_log_paths"`
}

type rotateCredsResponse struct {
	Status  string `json:"status"`
	Changed bool   `json:"changed"` // false means the platform handed back the credential we already had
	Error   string `json:"error,omitempty"`
	TS      string `json:"ts"`
}

type nebulaRequest struct {
	Action string `json:"action"` // "sync" or "restart"
}

// nebulaResponse reports only that the request was accepted. See handleNebula for
// why the result is not in here.
type nebulaResponse struct {
	Status string `json:"status"`
	Action string `json:"action,omitempty"`
	Error  string `json:"error,omitempty"`
	TS     string `json:"ts"`
}

// leafRefreshResponse is the outcome of one refresh. Changed means
// nats-leaf.conf was rewritten; Reloaded means the leaf was told to re-read it.
// Both are in the error reply too, because "rewritten but not reloaded" is the
// failure an operator most needs to tell apart from "nothing happened".
type leafRefreshResponse struct {
	Status   string `json:"status"`
	Changed  bool   `json:"changed"`
	Reloaded bool   `json:"reloaded"`
	Error    string `json:"error,omitempty"`
	TS       string `json:"ts"`
}

type errorResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	TS     string `json:"ts"`
}

// handlePing responds to ping commands
func (h *CommandHandlers) handlePing(msg micro.Request) {
	h.logger.Debug("Received ping command")

	h.reply(msg, pingResponse{
		Status: "pong",
		TS:     utils.NowRFC3339(),
	})

	h.logger.Debug("Sent pong response")
}

// handleRotateCreds asks the platform to re-mint this agent's NATS credential,
// writes it, and reconnects. The reply is sent and flushed BEFORE the reconnect,
// which drops the connection the reply travels on.
func (h *CommandHandlers) handleRotateCreds(msg micro.Request) {
	h.logger.Info("Received credential rotation command")

	if h.credsRotator == nil {
		h.logger.Warn("Credential rotation requested but this agent is not platform-managed",
			zap.String("auth_type", h.config.NATS.Auth.Type))
		h.respondError(msg, codeBadRequest, "credential rotation requires stone-age auth (this agent uses "+h.config.NATS.Auth.Type+")")
		return
	}

	changed, err := h.credsRotator.Rotate()
	if err != nil {
		h.logger.Error("Credential rotation failed", zap.Error(err))
		h.taskExecutor.RecordCommandError(err)
		h.fail(msg, codeInternal, err.Error(), rotateCredsResponse{
			Status: "error",
			Error:  err.Error(),
			TS:     utils.NowRFC3339(),
		})
		return
	}

	h.taskExecutor.RecordCommandSuccess()

	h.reply(msg, rotateCredsResponse{
		Status:  "success",
		Changed: changed,
		TS:      utils.NowRFC3339(),
	})

	if !changed {
		// The platform re-minted nothing, so the live connection is already using
		// the current credential and there is nothing to reconnect for
		h.logger.Warn("Credential rotation returned the credential already on disk")
		return
	}

	h.logger.Info("Credentials rotated, reconnecting to NATS")
	if err := h.natsClient.Flush(); err != nil {
		h.logger.Warn("Failed to flush rotation response before reconnect", zap.Error(err))
	}
	if err := h.natsClient.ForceReconnect(); err != nil {
		h.logger.Error("Failed to reconnect with rotated credentials", zap.Error(err))
	}
}

// handleNebula runs an action against the embedded overlay.
//
// THIS IS THE ONE HANDLER THAT ANSWERS BEFORE IT ACTS. When NATS rides the
// overlay, both actions interrupt the tunnel the request arrived through, and a
// later reply would never land. So "accepted" means the work has started, and
// cmd.health reports the outcome.
func (h *CommandHandlers) handleNebula(msg micro.Request) {
	var req nebulaRequest
	if err := json.Unmarshal(msg.Data(), &req); err != nil {
		h.logger.Error("Failed to parse nebula request", zap.Error(err))
		h.respondError(msg, codeBadRequest, "Invalid request format")
		h.taskExecutor.RecordCommandError(err)
		return
	}

	if h.nebulaCtl == nil {
		h.respondError(msg, codeBadRequest, "nebula is not enabled on this agent (set nebula.enabled: true)")
		return
	}

	switch req.Action {
	case "sync", "restart":
	default:
		h.respondError(msg, codeBadRequest, `action must be "sync" or "restart"`)
		return
	}

	h.logger.Info("Accepted nebula command", zap.String("action", req.Action))

	h.reply(msg, nebulaResponse{
		Status: "accepted",
		Action: req.Action,
		TS:     utils.NowRFC3339(),
	})

	// Get the acceptance onto the wire before touching the overlay it may be
	// riding on.
	if err := h.natsClient.Flush(); err != nil {
		h.logger.Warn("Failed to flush nebula acceptance before acting", zap.Error(err))
	}

	// handleWithRecovery wraps the handler, not anything the handler spawns, so
	// this goroutine needs its own: a panic in a detached goroutine takes the
	// process down.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				h.logger.Error("Panic in nebula command",
					zap.String("action", req.Action),
					zap.Any("panic", r))
			}
		}()

		h.runNebulaAction(req.Action)
	}()
}

// runNebulaAction performs the work behind an accepted nebula command. Its
// outcome reaches the caller through cmd.health, so everything here is logged
// rather than returned.
func (h *CommandHandlers) runNebulaAction(action string) {
	switch action {
	case "sync":
		changed, err := h.nebulaCtl.Sync()
		if err != nil {
			h.logger.Error("Nebula sync failed", zap.Error(err))
			h.taskExecutor.RecordCommandError(err)
			return
		}
		h.taskExecutor.RecordCommandSuccess()
		h.logger.Info("Nebula sync complete", zap.Bool("changed", changed))

	case "restart":
		if err := h.nebulaCtl.Restart(); err != nil {
			h.logger.Error("Nebula restart failed", zap.Error(err))
			h.taskExecutor.RecordCommandError(err)
			return
		}
		h.taskExecutor.RecordCommandSuccess()
		h.logger.Info("Nebula restart complete")
	}
}

// handleLeafRefresh runs one leaf preload refresh now: the thing to send after
// revoking a device that must stop connecting at a site immediately.
//
// It acts first and then answers with the outcome. Unlike cmd.nebula it can: a
// leaf reload drops only the connections the new JWT revokes.
func (h *CommandHandlers) handleLeafRefresh(msg micro.Request) {
	h.logger.Info("Received leaf refresh command")

	if h.leafRefresher == nil {
		h.respondError(msg, codeBadRequest, "leaf refresh is not available on this agent: it needs platform auth and a nats-leaf.conf written by `agent -leaf-config` beside nats.auth.creds_file")
		return
	}

	changed, reloaded, err := h.leafRefresher.Refresh()
	if err != nil {
		h.logger.Error("Leaf refresh failed",
			zap.Bool("changed", changed), zap.Error(err))
		h.taskExecutor.RecordCommandError(err)
		h.fail(msg, codeInternal, err.Error(), leafRefreshResponse{
			Status:   "error",
			Changed:  changed,
			Reloaded: reloaded,
			Error:    err.Error(),
			TS:       utils.NowRFC3339(),
		})
		return
	}

	h.taskExecutor.RecordCommandSuccess()
	h.logger.Info("Leaf refresh complete",
		zap.Bool("changed", changed), zap.Bool("reloaded", reloaded))
	h.reply(msg, leafRefreshResponse{
		Status:   "success",
		Changed:  changed,
		Reloaded: reloaded,
		TS:       utils.NowRFC3339(),
	})
}

// marshalFailure is the reply when a reply cannot be marshalled. Every response
// type here is plain strings and numbers, so this should never be sent.
var marshalFailure = []byte(`{"status":"error","error":"internal marshal failure"}`)

// replyHeadroom is what a reply body leaves free under the server's max_payload,
// which counts the error headers too.
const replyHeadroom = 4096

// maxReplyBody is the largest reply body this connection can send. The server
// announces max_payload on every connect, so it is read per reply.
func (h *CommandHandlers) maxReplyBody() int {
	return int(h.natsClient.conn.MaxPayload()) - replyHeadroom
}

// reply sends v as a successful command reply, and reports whether it did.
//
// A body over the server's max_payload cannot be sent at all, and the caller would
// see only a timeout, so it gets an error that says so.
func (h *CommandHandlers) reply(req micro.Request, v any) bool {
	body, err := json.Marshal(v)
	if err != nil {
		h.logger.Error("Failed to marshal command reply", zap.String("subject", req.Subject()), zap.Error(err))
		h.send(req, req.Error(codeInternal, "internal marshal failure", marshalFailure))
		return false
	}
	if limit := h.maxReplyBody(); len(body) > limit {
		h.logger.Warn("Command reply is too large to send",
			zap.String("subject", req.Subject()),
			zap.Int("bytes", len(body)),
			zap.Int("limit", limit))
		h.respondError(req, codeInternal, fmt.Sprintf("reply too large: %d bytes, limit %d; ask for less", len(body), limit))
		return false
	}
	h.send(req, req.Respond(body))
	return true
}

// fail sends v as an error reply: the JSON body plus the Nats-Service-Error
// headers.
//
// EVERY REPLY WHOSE STATUS IS "error" GOES THROUGH HERE. micro counts an error in
// $SRV.STATS only when the reply is sent with req.Error.
func (h *CommandHandlers) fail(req micro.Request, code, description string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		h.logger.Error("Failed to marshal command error reply", zap.String("subject", req.Subject()), zap.Error(err))
		code, description, body = codeInternal, "internal marshal failure", marshalFailure
	}
	h.send(req, req.Error(code, headerLine(description), body))
}

// respondError sends the generic error reply, for failures with nothing to say
// beyond the message.
func (h *CommandHandlers) respondError(req micro.Request, code, errorMsg string) {
	h.fail(req, code, errorMsg, errorResponse{
		Status: "error",
		Error:  errorMsg,
		TS:     utils.NowRFC3339(),
	})
}

// send logs a reply that could not be sent. The usual cause is a publish with
// no reply subject -- nobody is waiting -- so it is not worth more than debug.
func (h *CommandHandlers) send(req micro.Request, err error) {
	if err != nil {
		h.logger.Debug("Command reply not sent", zap.String("subject", req.Subject()), zap.Error(err))
	}
}

// headerLine makes an error message fit a header. A header value cannot span
// lines, and micro refuses an empty description; the whole message is in the
// JSON body either way.
func headerLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return "error"
	}
	return line
}

// handleServiceControl processes service start/stop/restart commands
func (h *CommandHandlers) handleServiceControl(msg micro.Request) {
	h.logger.Debug("Received service control command")

	// Parse request
	var req serviceControlRequest
	if err := json.Unmarshal(msg.Data(), &req); err != nil {
		h.logger.Error("Failed to parse service control request", zap.Error(err))
		h.respondError(msg, codeBadRequest, "Invalid request format")
		h.taskExecutor.RecordCommandError(err)
		return
	}

	h.logger.Info("Processing service control",
		zap.String("action", req.Action),
		zap.String("service", req.ServiceName))

	var result, serviceStatus string
	var err error
	if req.Action == "status" {
		var status *tasks.ServiceStatus
		status, err = h.taskExecutor.QueryService(req.ServiceName, h.config.Commands.AllowedServices)
		if err == nil {
			serviceStatus = status.Status
			result = fmt.Sprintf("Service %s is %s", req.ServiceName, status.Status)
		}
	} else {
		result, err = h.taskExecutor.ControlService(req.ServiceName, req.Action, h.config.Commands.AllowedServices)
	}
	if err != nil {
		h.logger.Error("Service control failed",
			zap.Error(err),
			zap.String("service", req.ServiceName),
			zap.String("action", req.Action))

		h.taskExecutor.RecordCommandError(err)

		h.fail(msg, codeInternal, err.Error(), serviceControlResponse{
			Status: "error",
			Error:  err.Error(),
			TS:     utils.NowRFC3339(),
		})
		return
	}

	h.taskExecutor.RecordCommandSuccess()

	h.reply(msg, serviceControlResponse{
		Status:        "success",
		ServiceName:   req.ServiceName,
		Action:        req.Action,
		Result:        result,
		ServiceStatus: serviceStatus,
		TS:            utils.NowRFC3339(),
	})

	h.logger.Info("Service control succeeded",
		zap.String("service", req.ServiceName),
		zap.String("action", req.Action))
}

// handleLogFetch retrieves log file contents
func (h *CommandHandlers) handleLogFetch(msg micro.Request) {
	h.logger.Debug("Received log fetch command")

	// Parse request
	var req logFetchRequest
	if err := json.Unmarshal(msg.Data(), &req); err != nil {
		h.logger.Error("Failed to parse log fetch request", zap.Error(err))
		h.respondError(msg, codeBadRequest, "Invalid request format")
		h.taskExecutor.RecordCommandError(err)
		return
	}

	h.logger.Info("Fetching log file",
		zap.String("path", req.LogPath),
		zap.Int("lines", req.Lines))

	// Fetch log lines
	lines, err := h.taskExecutor.FetchLogLines(req.LogPath, req.Lines, h.config.Commands.AllowedLogPaths)
	if err != nil {
		h.logger.Error("Log fetch failed",
			zap.Error(err),
			zap.String("path", req.LogPath))

		h.taskExecutor.RecordCommandError(err)

		h.fail(msg, codeInternal, err.Error(), logFetchResponse{
			Status: "error",
			Error:  err.Error(),
			TS:     utils.NowRFC3339(),
		})
		return
	}

	if !h.reply(msg, logFetchResponse{
		Status:     "success",
		LogPath:    req.LogPath,
		Lines:      lines,
		TotalLines: len(lines),
		TS:         utils.NowRFC3339(),
	}) {
		h.taskExecutor.RecordCommandError(fmt.Errorf("log reply for %s could not be sent", req.LogPath))
		return
	}

	h.taskExecutor.RecordCommandSuccess()

	h.logger.Info("Log fetch succeeded",
		zap.String("path", req.LogPath),
		zap.Int("lines", len(lines)))
}

// handleCustomExec executes whitelisted PowerShell commands or scripts
func (h *CommandHandlers) handleCustomExec(msg micro.Request) {
	h.logger.Debug("Received custom exec command")

	// Parse request
	var req customExecRequest
	if err := json.Unmarshal(msg.Data(), &req); err != nil {
		h.logger.Error("Failed to parse exec request", zap.Error(err))
		h.respondError(msg, codeBadRequest, "Invalid request format")
		h.taskExecutor.RecordCommandError(err)
		return
	}

	h.logger.Info("Executing custom command", zap.String("command", req.Command))

	// Execute command with configured timeout and scripts directory
	output, exitCode, err := h.taskExecutor.ExecuteCommand(
		req.Command,
		h.config.Commands.AllowedCommands,
		h.config.Commands.ScriptsDirectory,
		h.config.Commands.Timeout,
	)
	response := fitExecResponse(execResponse(req.Command, output, exitCode, err), output, h.maxReplyBody())
	if err != nil {
		h.taskExecutor.RecordCommandError(err)
		h.fail(msg, codeInternal, err.Error(), response)
		return
	}

	h.taskExecutor.RecordCommandSuccess()
	h.reply(msg, response)
}

// execResponse is the cmd.exec reply for every outcome.
//
// A command that ran and exited non-zero is "error", and still carries its output
// and exit code. exitCode is -1 when the command never ran. Output is included
// whenever the command ran or left partial output behind (a timeout).
func execResponse(command, output string, exitCode int, err error) customExecResponse {
	resp := customExecResponse{
		Status:  "success",
		Command: command,
		TS:      utils.NowRFC3339(),
	}
	if err != nil {
		resp.Status = "error"
		resp.Error = err.Error()
	}
	if exitCode >= 0 {
		resp.ExitCode = &exitCode
	}
	if exitCode >= 0 || output != "" {
		resp.Output = encodeOutput(output)
	}
	return resp
}

// fitExecResponse shortens the output of a reply that would not fit in limit
// bytes. The command has already run, so its status and exit code must arrive
// whatever it printed.
//
// It keeps the start and the end, because combineOutput puts stderr last. Shortened
// output is always a string, even if the whole was JSON. The loop is there because
// JSON escaping makes the encoded size hard to predict.
func fitExecResponse(resp customExecResponse, output string, limit int) customExecResponse {
	for keep := len(output); ; {
		body, err := json.Marshal(resp)
		if err != nil || len(body) <= limit || keep == 0 {
			return resp
		}
		keep = min(keep*limit/len(body), keep-1) * 9 / 10
		half := keep / 2
		resp.Output, _ = json.Marshal(fmt.Sprintf("%s\n[output truncated: %d of %d bytes shown]\n%s",
			output[:half], 2*half, len(output), output[len(output)-half:]))
	}
}

// encodeOutput embeds output that is valid JSON as JSON, so a script that
// prints an object arrives as an object, and anything else as a string.
func encodeOutput(output string) json.RawMessage {
	trimmed := strings.TrimSpace(output)
	if trimmed != "" && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	encoded, _ := json.Marshal(output) // a string always marshals
	return encoded
}

// handleHealth returns enhanced agent health information
func (h *CommandHandlers) handleHealth(msg micro.Request) {
	h.logger.Debug("Received health check command")

	// Get agent metrics
	agentMetrics := h.taskExecutor.GetAgentMetrics()

	// Get task metrics
	taskMetrics := h.taskExecutor.GetTaskMetrics()

	// Get NATS connection health
	natsHealth := h.getNATSHealth()

	// Get config info
	configInfo := h.getConfigInfo()

	// Get OS information
	osInfo := h.getOSInfo()

	// Overlay state, when there is an overlay
	var nebulaHealth *nebula.Health
	if h.nebulaCtl != nil {
		nebulaHealth = h.nebulaCtl.Health()
	}

	// The readiness report, which is also what decides the status below
	var report *health.Report
	if h.reporter != nil {
		report = h.reporter.Report()
	}

	status := determineHealthStatus(report)

	h.reply(msg, healthResponse{
		Status:   status,
		TS:       utils.NowRFC3339(),
		Hostname: tasks.Hostname(),
		Agent:    agentMetrics,
		NATS:     natsHealth,
		Tasks:    taskMetrics,
		Config:   configInfo,
		OS:       osInfo,
		Nebula:   nebulaHealth,
		Checks:   report,
	})

	h.logger.Debug("Sent health response",
		zap.String("status", status),
		zap.Float64("memory_mb", agentMetrics.MemoryUsageMB),
		zap.Int("goroutines", agentMetrics.Goroutines),
		zap.String("platform", osInfo.Platform))
}

// getNATSHealth collects NATS connection health information
func (h *CommandHandlers) getNATSHealth() *NATSHealth {
	stats := h.natsClient.Stats()

	health := &NATSHealth{
		Connected:  h.natsClient.IsConnected(),
		JetStream:  h.natsClient.IsJetStreamAvailable(),
		Reconnects: uint64(stats.Reconnects),
		InMsgs:     stats.InMsgs,
		OutMsgs:    stats.OutMsgs,
		InBytes:    stats.InBytes,
		OutBytes:   stats.OutBytes,
	}

	// Add server info if connected
	if health.Connected {
		health.ServerURL = h.natsClient.conn.ConnectedUrl()
		health.ServerID = h.natsClient.conn.ConnectedServerId()
	}

	return health
}

// getConfigInfo returns configuration summary
func (h *CommandHandlers) getConfigInfo() *ConfigInfo {
	enabledTasks := []string{}

	if h.config.Tasks.Heartbeat.Enabled {
		enabledTasks = append(enabledTasks, "heartbeat")
	}
	if h.config.Tasks.SystemMetrics.Enabled {
		enabledTasks = append(enabledTasks, "system_metrics")
	}
	if h.config.Tasks.ServiceCheck.Enabled {
		enabledTasks = append(enabledTasks, "service_check")
	}
	if h.config.Tasks.Inventory.Enabled {
		enabledTasks = append(enabledTasks, "inventory")
	}
	// The two internal jobs are reported only when they are actually scheduled.
	// Each condition mirrors the one in scheduler.scheduleTasks, and each is the
	// presence of the interface the scheduler needs rather than a config key —
	// the same test, so this list cannot claim a job that is not running.
	if h.credsRotator != nil && h.config.Platform.SyncInterval > 0 {
		enabledTasks = append(enabledTasks, "creds_sync")
	}
	if h.nebulaCtl != nil {
		enabledTasks = append(enabledTasks, "nebula_sync")
	}
	if h.leafRefresher != nil && h.config.Platform.LeafRefreshInterval > 0 {
		enabledTasks = append(enabledTasks, "leaf_refresh")
	}

	return &ConfigInfo{
		Code:            h.code,
		Location:        h.config.Location,
		SubjectPrefix:   h.subjectPrefix,
		Version:         h.version,
		EnabledTasks:    enabledTasks,
		AllowedCommands: h.config.Commands.AllowedCommands,
		AllowedServices: h.config.Commands.AllowedServices,
		AllowedLogPaths: h.config.Commands.AllowedLogPaths,
	}
}

// getOSInfo returns operating system information
// This provides immediate platform detection without requiring JetStream queries
func (h *CommandHandlers) getOSInfo() *tasks.OSInfo {
	osInfo, err := tasks.GetOSInfo()
	if err != nil {
		h.logger.Warn("Failed to get OS info for health check", zap.Error(err))
		// Return basic info with at least the platform
		return &tasks.OSInfo{
			Name:     "Unknown",
			Version:  "Unknown",
			Build:    "Unknown",
			Platform: runtime.GOOS,
		}
	}
	return osInfo
}

// determineHealthStatus maps the readiness report onto the three words this
// command answers with. It is a pure function of the report, so cmd.health and
// /ready cannot disagree:
//
//	fail  -> unhealthy   the agent is not doing its job
//	warn  -> degraded    it works, and someone should look at it
//	ok    -> healthy
//
// A nil report, before the first probe, is "degraded": a diagnostic that has not
// run is not a clean bill of health.
func determineHealthStatus(rep *health.Report) string {
	if rep == nil {
		return "degraded"
	}

	switch rep.State {
	case health.StateFail:
		return "unhealthy"
	case health.StateWarn:
		return "degraded"
	case health.StateOK:
		return "healthy"
	default:
		// Every check skipped. Not a clean bill of health: nothing was examined.
		return "degraded"
	}
}
