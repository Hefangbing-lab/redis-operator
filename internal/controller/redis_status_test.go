package controller

import "testing"

func TestParseReplication(t *testing.T) {
	info := map[string]string{
		"role":             "master",
		"connected_slaves": "2",
		"slave0":           "ip=10.244.0.7,port=6379,state=online,offset=100,lag=0",
		"slave1":           "ip=10.244.0.8,port=6379,state=send_bulk,offset=0,lag=1",
		// slave_repl_offset is a scalar field of the master, not a replica.
		"slave_repl_offset": "100",
	}

	state := parseReplication(info)

	if state.Role != "master" {
		t.Fatalf("role = %q, want master", state.Role)
	}
	if state.ConnectedSlaves != 2 {
		t.Fatalf("connected slaves = %d, want 2", state.ConnectedSlaves)
	}
	if len(state.Slaves) != 2 {
		t.Fatalf("parsed %d slave lines, want 2: %v", len(state.Slaves), state.Slaves)
	}
	if state.OnlineSlaves != 1 {
		t.Fatalf("online slaves = %d, want 1", state.OnlineSlaves)
	}
	// Only the replica that finished the synchronisation counts.
	if got := state.ReplicaCount(); got != 1 {
		t.Fatalf("replica count = %d, want 1", got)
	}
}

func TestReplicaCountFallsBackToConnectedSlaves(t *testing.T) {
	state := parseReplication(map[string]string{
		"role":             "master",
		"connected_slaves": "3",
	})

	if got := state.ReplicaCount(); got != 3 {
		t.Fatalf("replica count = %d, want 3", got)
	}
}

func TestParseReplicationOfAReplica(t *testing.T) {
	state := parseReplication(map[string]string{
		"role":               "slave",
		"master_host":        "mycache-0.mycache-headless.default.svc.cluster.local",
		"master_link_status": "up",
	})

	if state.Role != "slave" {
		t.Fatalf("role = %q, want slave", state.Role)
	}
	if got := state.ReplicaCount(); got != 0 {
		t.Fatalf("replica count = %d, want 0", got)
	}
}
