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

// LiveService is the part of a service's state every Pod member may see, in
// pod_services events and in the answers a member who is not the owner gets:
// its name and state only. Pids, times, exit codes and restart counts are the
// owner's (they say what the Pod's processes are doing), in the full Status.
type LiveService struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// LiveView is the part of a view every Pod member may see: enough to open a
// Webview tile for it (its name, title and mode, and the service it shows),
// with no port or path.
type LiveView struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Mode    string `json:"mode"`
	Service string `json:"service,omitempty"`
}

// Event is the payload of a pod_services SSE event, sent when any service's
// live state or the declared views change, and the body every Pod member but
// the owner gets from GET /api/pods/{podID}/services and from service
// actions. It carries no definitions (commands, cwd, env names, ports),
// messages, logs or error text, which can hold text from inside the Pod; the
// owner fetches the full Status for those. Services carry only their name
// and state. View names and titles are the one text from the file it carries
// (a title with control or format characters makes the file invalid, and a
// file with errors carries no views).
type Event struct {
	PodID            string        `json:"pod_id"`
	ContainerRunning bool          `json:"container_running"`
	Locked           bool          `json:"locked,omitempty"`
	ConfigKnown      bool          `json:"config_known"`
	ConfigInvalid    bool          `json:"config_invalid,omitempty"`
	Services         []LiveService `json:"services"`
	Views            []LiveView    `json:"views"`
}

// LiveViews returns what every Pod member may see of views.
func LiveViews(views []View) []LiveView {
	out := make([]LiveView, 0, len(views))
	for _, v := range views {
		out = append(out, LiveView{Name: v.Name, Title: v.Title, Mode: v.Mode, Service: v.Service})
	}
	return out
}

// LogPathFor returns the log file of a service inside the Pod.
func LogPathFor(name string) string { return LogDir + "/" + name + ".log" }

// Live returns the part of a status every Pod member may see: the same as a
// pod_services event (services' names and states, and views' names, titles
// and modes; no views while the file has errors).
func (st Status) Live() Event {
	ev := Event{PodID: st.PodID, ContainerRunning: st.ContainerRunning, Locked: st.Locked, ConfigKnown: st.ConfigKnown,
		ConfigInvalid: st.ConfigError != "", Services: []LiveService{}, Views: []LiveView{}}
	if st.ConfigError == "" {
		ev.Views = LiveViews(st.Views)
	}
	for _, s := range st.Services {
		ev.Services = append(ev.Services, LiveService{Name: s.Name, State: s.State})
	}
	return ev
}
