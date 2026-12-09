// Package compliance reads the host policy and checks it at host and sandbox startup.
package compliance

import (
	"errors"
	"os"
	"strings"
)

// Env is the host-owned switch inherited by worker processes.
const Env = "AGENTPLANE_COMPLIANCE"

// Mode reports the selected mode without checking the process identity.
func Mode() (enabled bool, err error) {
	value, set := os.LookupEnv(Env)
	return mode(value, set)
}

// Check reports the selected mode after checking the current process identity.
func Check() (enabled bool, err error) {
	value, set := os.LookupEnv(Env)
	return check(value, set, os.Geteuid())
}

func mode(value string, set bool) (bool, error) {
	if set {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "on":
		case "false", "off":
			return false, nil
		default:
			return false, errors.New(Env + " must be true, on, false, or off")
		}
	}
	return true, nil
}

func check(value string, set bool, euid int) (bool, error) {
	enabled, err := mode(value, set)
	if err != nil || !enabled {
		return false, err
	}
	if euid == 0 {
		return false, errors.New("AgentPlane compliance mode requires a non-root process")
	}
	return true, nil
}
