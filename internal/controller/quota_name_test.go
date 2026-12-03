package controller

import "testing"

func TestQuotaNameFromMessage(t *testing.T) {
	cases := map[string]string{
		`pods "web-0" is forbidden: exceeded quota: compute, requested: cpu=1, used: cpu=10, limited: cpu=10`: "compute",
		"exceeded quota: compute-large, requested: cpu=1":                                                     "compute-large",
		"exceeded quota: compute": "compute",
		"some other failure":      "",
	}
	for msg, want := range cases {
		if got := quotaNameFromMessage(msg); got != want {
			t.Errorf("quotaNameFromMessage(%q) = %q, want %q", msg, got, want)
		}
	}
}
