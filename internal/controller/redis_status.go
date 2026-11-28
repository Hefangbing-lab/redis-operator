package controller

import (
	"regexp"
	"strconv"
	"strings"
)

// slaveKeyPattern matches the per replica lines of "INFO replication"
// (slave0, slave1, ...). It deliberately does not match slave_repl_offset,
// which is a single scalar field of the master.
var slaveKeyPattern = regexp.MustCompile(`^slave[0-9]+$`)

// replicationState is the subset of "INFO replication" the operator cares about.
type replicationState struct {
	// Role is "master" or "slave".
	Role string
	// ConnectedSlaves is the value of connected_slaves: the number of replicas
	// with an open replication connection, including the ones that are still
	// synchronising.
	ConnectedSlaves int32
	// OnlineSlaves is the number of replicas that finished the synchronisation
	// (state=online).
	OnlineSlaves int32
	// Slaves holds the raw slaveN lines, keyed by their name.
	Slaves map[string]string
}

// ReplicaCount returns the number of replicas that are really attached to the
// master.
//
// The per replica lines are authoritative: a replica that is still in state=sync
// or state=send_bulk is connected but not usable yet, and connected_slaves
// counts it as well. connected_slaves is only used as a fallback for servers
// that do not expose the per replica lines at all.
func (s replicationState) ReplicaCount() int32 {
	if len(s.Slaves) > 0 {
		return s.OnlineSlaves
	}
	return s.ConnectedSlaves
}

// parseReplication turns the map returned by INFO replication into a
// replicationState.
func parseReplication(info map[string]string) replicationState {
	state := replicationState{
		Role:   info["role"],
		Slaves: map[string]string{},
	}

	if raw, ok := info["connected_slaves"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			state.ConnectedSlaves = int32(n)
		}
	}

	for key, value := range info {
		if !slaveKeyPattern.MatchString(key) {
			continue
		}
		state.Slaves[key] = value
		if strings.Contains(value, "state=online") {
			state.OnlineSlaves++
		}
	}

	return state
}
