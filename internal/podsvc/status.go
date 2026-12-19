package podsvc

import "time"

// Service states reported by the supervisor.
const (
	StateStopped  = "stopped"  // not running: never started, stopped, or the container is gone
	StateStarting = "starting" // being launched
	StateRunning  = "running"  // its process is alive
	StateBackoff  = "backoff"  // exited; restarts at NextRestartAt
	StateFailed   = "failed"   // gave up after repeated quick failures, or could not be launched
	StateExited   = "exited"   // exited and its restart policy does not restart it
)

// ServiceStatus is a service's definition and live state.
type ServiceStatus struct {
	Name          string     `json:"name"`
	State         string     `json:"state"`
	PID           int        `json:"pid,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	ExitedAt      *time.Time `json:"exited_at,omitempty"`
	LastExitCode  *int       `json:"last_exit_code,omitempty"`
	Restarts      int        `json:"restarts"`
	NextRestartAt *time.Time `json:"next_restart_at,omitempty"`
	Message       string     `json:"message,omitempty"`
	// Orphan marks a service found running after a Ratchet restart that the
	// current file does not declare. Reload stops it.
	Orphan bool `json:"orphan,omitempty"`

	// Definition (absent for an orphan). Env values are never reported.
	Shell     string   `json:"shell,omitempty"`
	Argv      []string `json:"argv,omitempty"`
	Cwd       string   `json:"cwd,omitempty"`
	EnvNames  []string `json:"env_names,omitempty"`
	Port      int      `json:"port,omitempty"`
	Restart   string   `json:"restart,omitempty"`
	Autostart bool     `json:"autostart"`
	LogPath   string   `json:"log_path"`
}

// Status is everything the API reports about a Pod's services.
type Status struct {
	PodID string `json:"pod_id"`
	// ContainerRunning is false when the Pod is asleep: services are then all
	// stopped, and Services/Views come from the last file read, if any.
	ContainerRunning bool `json:"container_running"`
	Encrypted        bool `json:"encrypted,omitempty"`
	Locked           bool `json:"locked,omitempty"`

	ConfigPath     string     `json:"config_path"`
	ConfigFound    bool       `json:"config_found"`
	ConfigError    string     `json:"config_error,omitempty"`
	ConfigLoadedAt *time.Time `json:"config_loaded_at,omitempty"`
	// ConfigKnown is false when the file has not been read since Ratchet
	// started (a sleeping Pod is never booted just to read it).
	ConfigKnown bool `json:"config_known"`

	Services []ServiceStatus `json:"services"`
	Views    []View          `json:"views"`
}

// LiveService is the part of a service's state sent in pod_services events.
type LiveService struct {
	Name          string     `json:"name"`
	State         string     `json:"state"`
	PID           int        `json:"pid,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	LastExitCode  *int       `json:"last_exit_code,omitempty"`
	Restarts      int        `json:"restarts"`
	NextRestartAt *time.Time `json:"next_restart_at,omitempty"`
}

// Event is the payload of a pod_services SSE event, sent when any service's
// live state changes. It carries no definitions, views, messages or error
// text (which can hold text from inside the Pod); clients fetch the owner-only
// GET /api/pods/{podID}/services for those.
type Event struct {
	PodID            string        `json:"pod_id"`
	ContainerRunning bool          `json:"container_running"`
	ConfigInvalid    bool          `json:"config_invalid,omitempty"`
	Services         []LiveService `json:"services"`
}

// LogPathFor returns the log file of a service inside the Pod.
func LogPathFor(name string) string { return LogDir + "/" + name + ".log" }

// Live returns the part of a status every Pod member may see: the same as a
// pod_services event (names, states, pids, times, restart counts).
func (st Status) Live() Event {
	ev := Event{PodID: st.PodID, ContainerRunning: st.ContainerRunning, ConfigInvalid: st.ConfigError != "", Services: []LiveService{}}
	for _, s := range st.Services {
		ev.Services = append(ev.Services, LiveService{Name: s.Name, State: s.State, PID: s.PID, StartedAt: s.StartedAt,
			LastExitCode: s.LastExitCode, Restarts: s.Restarts, NextRestartAt: s.NextRestartAt})
	}
	return ev
}
