// Package api defines the JSON messages between the web UI and the agent.
package api

import "time"

// State is what the agent is doing.
type State string

const (
	Idle    State = "idle"
	Busy    State = "busy" // mounting or ejecting
	Mounted State = "mounted"
	Running State = "running"
)

type Status struct {
	State       State        `json:"state"`
	MountedDisk string       `json:"mounted_disk,omitempty"`
	Run         *RunInfo     `json:"run,omitempty"`
	Disks       []DiskStatus `json:"disks"`
	Due         Due          `json:"due"`
	Modules     []Module     `json:"modules"`
}

type RunInfo struct {
	ID        int64     `json:"id"`
	Disk      string    `json:"disk"`
	StartedAt time.Time `json:"started_at"`
	Current   string    `json:"current"`
	Modules   []string  `json:"modules"`
	// Steps is the run's timeline: every module, then maintenance and unmount.
	Steps []Step `json:"steps"`
}

// Step states. Finished modules take their result status.
const (
	StepPending = "pending"
	StepRunning = "running"
)

// Step is one entry of a run's timeline.
type Step struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// Final steps after the modules.
const (
	StepMaintenance = "maintenance"
	StepUnmount     = "unmount"
)

type DiskStatus struct {
	Name          string    `json:"name"`
	Present       bool      `json:"present"`
	Device        string    `json:"device,omitempty"`
	Model         string    `json:"model,omitempty"`
	SizeBytes     int64     `json:"size_bytes"`
	FreeBytes     int64     `json:"free_bytes"`
	LastSeenAt    time.Time `json:"last_seen_at"`
	LastSuccessAt time.Time `json:"last_success_at"`
}

type Due struct {
	Disk        string    `json:"disk"`
	LastSuccess time.Time `json:"last_success"`
	At          time.Time `json:"at"`
	Overdue     bool      `json:"overdue"`
}

type Module struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Summary string `json:"summary"`
}

type MountRequest struct {
	Disk     string `json:"disk"`
	Password string `json:"password"`
}

type RunRequest struct {
	Modules []string `json:"modules"`
}

type RunStarted struct {
	ID int64 `json:"id"`
}

type Error struct {
	Error string `json:"error"`
}
