package tasks

import (
	"fmt"
	"time"
)

// serviceCommandTimeout bounds external service-control commands (systemctl,
// rc.d) so a hung service manager cannot block the NATS command handler
// indefinitely. The Windows SCM implementation uses it as its stop wait.
const serviceCommandTimeout = 30 * time.Second

// checkServiceRequest is the cmd.service gate, in one copy for every platform: the
// service must be allowlisted and the action one of start, stop or restart. Call
// it before touching the service manager, so a bad action gets the same answer
// whoever runs the agent. The status action goes to QueryService instead; the
// error names it because the caller can choose it too.
func checkServiceRequest(name, action string, allowedServices []string) error {
	if !isServiceAllowed(name, allowedServices) {
		return fmt.Errorf("service not in allowed list: %s", name)
	}
	switch action {
	case "start", "stop", "restart":
		return nil
	}
	return fmt.Errorf("invalid action: %s (must be start, stop, restart or status)", action)
}

// QueryService answers cmd.service's status action for one service. It uses the
// same allowlist as the control actions and the same GetServiceStatuses call as
// the service_check telemetry, so the two cannot disagree. A service that does not
// exist answers NotInstalled, not an error.
func (e *Executor) QueryService(name string, allowedServices []string) (*ServiceStatus, error) {
	if !isServiceAllowed(name, allowedServices) {
		return nil, fmt.Errorf("service not in allowed list: %s", name)
	}
	statuses, err := e.GetServiceStatuses([]string{name})
	if err != nil {
		return nil, err
	}
	return &statuses[0], nil
}

// isServiceAllowed checks if a service is in the allowed list
func isServiceAllowed(name string, allowedServices []string) bool {
	for _, allowed := range allowedServices {
		if name == allowed {
			return true
		}
	}
	return false
}

// ServiceStatus represents the status of a system service
// This structure is shared across all platforms (Windows, Linux, FreeBSD)
type ServiceStatus struct {
	Name   string `json:"name"`
	Status string `json:"status"` // One of the ServiceStatus* constants below
}

// ServiceStatusMessage is the telemetry payload for a service check.
// Code/Location are stamped by the scheduler before publishing.
type ServiceStatusMessage struct {
	Code     string          `json:"code"`
	Location string          `json:"location"`
	Services []ServiceStatus `json:"services"`
	TS       string          `json:"ts"`
}

// Service status constants - platform-agnostic
// All platform-specific implementations should map their native statuses to these constants
const (
	// ServiceStatusRunning indicates the service is currently running
	ServiceStatusRunning = "Running"

	// ServiceStatusStopped indicates the service is stopped
	ServiceStatusStopped = "Stopped"

	// ServiceStatusStarting indicates the service is in the process of starting
	ServiceStatusStarting = "Starting"

	// ServiceStatusStopping indicates the service is in the process of stopping
	ServiceStatusStopping = "Stopping"

	// ServiceStatusError indicates the service is in an error state (e.g., failed to start)
	ServiceStatusError = "Error"

	// ServiceStatusUnknown indicates the service status could not be determined
	ServiceStatusUnknown = "Unknown"

	// ServiceStatusNotInstalled indicates the service is not installed on the system
	ServiceStatusNotInstalled = "NotInstalled"
)

// Platform-specific implementations:
// - Windows: internal/tasks/service_windows.go
// - Linux:   internal/tasks/service_linux.go
// - FreeBSD: internal/tasks/service_freebsd.go
// - Stub:    internal/tasks/service_stub.go (for unsupported platforms)
