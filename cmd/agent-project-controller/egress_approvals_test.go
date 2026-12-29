package main

import "testing"

func TestEgressApprovalsEnvironmentFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		value, role string
		database    bool
		want, bad   bool
	}{
		{"", "", false, false, false},
		{"false", "", true, false, false},
		{"true", "exec", true, true, false},
		{"true", "exec", false, false, true},
		{"true", "", true, false, true},
		{"TRUE", "exec", true, false, true},
		{"yes", "exec", true, false, true},
	} {
		t.Run(tc.value+"/"+tc.role, func(t *testing.T) {
			t.Setenv("EGRESS_APPROVALS_ENABLED", tc.value)
			t.Setenv("WORKER_EXEC_CLUSTER_ROLE", tc.role)
			got, err := egressApprovalsFromEnv(tc.database)
			if got != tc.want || (err != nil) != tc.bad {
				t.Fatal(got, err)
			}
		})
	}
}
