package git

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"text/template"

	"github.com/google/go-github/v75/github"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestApplyChangesToYaml(t *testing.T) {
	g := NewWithT(t)

	tests := []struct {
		name     string
		input    string
		limits   map[corev1.ResourceName]resource.Quantity
		expected []string // Substrings to expect
	}{
		{
			name: "Simple replacement",
			input: `apiVersion: v1
kind: ResourceQuota
metadata:
  name: test
spec:
  hard:
    cpu: "1000m"
    memory: 1Gi
`,
			limits: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("2Gi"),
			},
			expected: []string{`cpu: "2"`, `memory: "2Gi"`},
		},
		{
			name: "Preserve comments",
			input: `apiVersion: v1
kind: ResourceQuota
metadata:
  name: test # My Quota
spec:
  hard:
    # CPU Limit
    cpu: "1000m"
    pods: "10"
`,
			limits: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
			expected: []string{`# CPU Limit`, `cpu: "4"`, `pods: "10"`},
		},
		{
			name: "Handle requests.cpu format",
			input: `apiVersion: v1
kind: ResourceQuota
metadata:
  name: test
spec:
  hard:
    requests.cpu: "500m"
`,
			limits: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceRequestsCPU: resource.MustParse("1"),
			},
			expected: []string{`requests.cpu: "1"`},
		},
		{
			name: "Handle storage short name",
			input: `apiVersion: v1
kind: ResourceQuota
metadata:
  name: test
spec:
  hard:
    storage: "10Gi"
`,
			limits: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceRequestsStorage: resource.MustParse("20Gi"),
			},
			expected: []string{`storage: "20Gi"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := applyChangesToYaml(tt.input, "default", "test", tt.limits)
			for _, exp := range tt.expected {
				g.Expect(got).To(ContainSubstring(exp))
			}
		})
	}
}

func TestApplyChangesToYaml_MultiDoc(t *testing.T) {
	g := NewWithT(t)

	// Scenario: A file with a Pod and a ResourceQuota.
	// The Pod should NOT be touched.
	// The Quota SHOULD be updated.

	yamlContent := `apiVersion: v1
kind: Pod
metadata:
  name: my-pod
spec:
  containers:
  - name: nginx
    image: nginx
    resources:
      requests:
        cpu: "100m"
---
apiVersion: v1
kind: ResourceQuota
metadata:
  name: my-quota
spec:
  hard:
    cpu: "1"
    requests.cpu: "1"
`

	limits := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("2"),
	}

	newContent := applyChangesToYaml(yamlContent, "default", "my-quota", limits)

	// Check that Pod cpu is STILL 100m
	g.Expect(newContent).To(ContainSubstring(`cpu: "100m"`), "Pod CPU should not be changed")

	// Check that Quota cpu is NOW 2
	g.Expect(newContent).To(ContainSubstring(`requests.cpu: "2"`), "Quota requests.cpu should be updated")
}

func TestApplyChangesToYaml_PodOnly(t *testing.T) {
	g := NewWithT(t)

	// Scenario: A file with only a Pod.
	// It should NOT be touched.

	yamlContent := `apiVersion: v1
kind: Pod
metadata:
  name: my-pod
spec:
  containers:
  - name: nginx
    image: nginx
    resources:
      requests:
        cpu: "100m"
`

	limits := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("2"),
	}

	newContent := applyChangesToYaml(yamlContent, "default", "my-quota", limits)

	g.Expect(newContent).To(ContainSubstring(`cpu: "100m"`), "Pod CPU should not be changed")
	g.Expect(newContent).NotTo(ContainSubstring(`cpu: "2"`), "Pod CPU should not be updated to 2")
}

func TestGeneratePRBody(t *testing.T) {
	g := NewWithT(t)

	limits := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceCPU: resource.MustParse("10"),
	}

	body := generatePRBody("prod-eu", "default", "my-quota", DirectionGrow, limits)

	g.Expect(body).To(ContainSubstring("Quota Resize Recommendation"))
	g.Expect(body).To(ContainSubstring("default"))
	g.Expect(body).To(ContainSubstring("my-quota"))
	g.Expect(body).To(ContainSubstring("| cpu | 10 |"))
	g.Expect(body).To(ContainSubstring("`prod-eu`"))
	g.Expect(body).To(ContainSubstring("need to increase"))

	shrink := generatePRBody("prod-eu", "default", "my-quota", DirectionShrink, limits)
	g.Expect(shrink).To(ContainSubstring("need to decrease"))
}

func TestGetPRStatus(t *testing.T) {
	g := NewWithT(t)

	// Mock GitHub API
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	mux.HandleFunc("/repos/o/r/pulls/123", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"state": "open", "merged": false, "head": {"sha": "head-sha"}}`)
	})

	mux.HandleFunc("/repos/o/r/commits/head-sha/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"state": "pending", "total_count": 0}`)
	})
	mux.HandleFunc("/repos/o/r/commits/head-sha/check-runs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"total_count": 1, "check_runs": [{"status": "completed", "conclusion": "failure"}]}`)
	})

	mux.HandleFunc("/repos/o/r/pulls/456", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"state": "closed", "merged": true}`)
	})

	// Setup Client
	client := github.NewClient(nil)
	serverURL, _ := url.Parse(server.URL + "/")
	client.BaseURL = serverURL
	client.UploadURL = serverURL

	provider := &GitHubProvider{
		client:       client,
		owner:        "o",
		repo:         "r",
		pathTemplate: nil, // Not used here
	}

	// Test Open PR
	status, err := provider.GetPRStatus(context.TODO(), 123)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(status.IsOpen).To(BeTrue())
	g.Expect(status.IsMerged).To(BeFalse())
	g.Expect(status.HeadSHA).To(Equal("head-sha"))
	// An Actions-only repository: no commit statuses, one failed check run.
	// It must not look like "no CI".
	g.Expect(status.ChecksTotalCount).To(Equal(1))
	g.Expect(status.ChecksState).To(Equal("failure"))

	// Test Merged PR
	status, err = provider.GetPRStatus(context.TODO(), 456)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(status.IsOpen).To(BeFalse())
	g.Expect(status.IsMerged).To(BeTrue())
}

func TestCreatePR(t *testing.T) {
	g := NewWithT(t)

	// Mock GitHub API
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	// 1. Get Repo
	mux.HandleFunc("/repos/o/r", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"default_branch": "main"}`)
	})

	// 2. Get Base Ref
	mux.HandleFunc("/repos/o/r/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"object": {"sha": "base-sha"}}`)
	})

	// 3. Create Ref
	mux.HandleFunc("/repos/o/r/git/refs", func(w http.ResponseWriter, r *http.Request) {
		g.Expect(r.Method).To(Equal("POST"))
		_, _ = fmt.Fprint(w, `{"ref": "refs/heads/new-branch"}`)
	})

	// 4. List Files (Find Quota)
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default", func(w http.ResponseWriter, r *http.Request) {
		// Return a list of files
		_, _ = fmt.Fprint(w, `[
			{"name": "quota.yaml", "path": "managed-resources/cluster/default/quota.yaml", "type": "file"}
		]`)
	})

	// 5. Get File Content & 6. Update File
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default/quota.yaml", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			// Return content
			_, _ = fmt.Fprint(w, `{"content": "a2luZDogUmVzb3VyY2VRdW90YQptZXRhZGF0YToKICBuYW1lOiBteS1xdW90YQpzcGVjOgogIGhhcmQ6CiAgICByZXF1ZXN0cy5jcHU6IDE=", "encoding": "base64", "sha": "file-sha"}`)
		case "PUT":
			_, _ = fmt.Fprint(w, `{"commit": {"sha": "new-sha"}}`)
		}
	}) // 7. Create PR
	mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		g.Expect(r.Method).To(Equal("POST"))
		_, _ = fmt.Fprint(w, `{"number": 101, "state": "open"}`)
	})

	// 8. Add Labels
	mux.HandleFunc("/repos/o/r/issues/101/labels", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `[]`)
	})

	// Setup Client
	client := github.NewClient(nil)
	serverURL, _ := url.Parse(server.URL + "/")
	client.BaseURL = serverURL
	client.UploadURL = serverURL

	tmpl := template.Must(template.New("path").Parse("managed-resources/{{ .Cluster }}/{{ .Namespace }}"))

	provider := &GitHubProvider{
		client:       client,
		owner:        "o",
		repo:         "r",
		clusterName:  "cluster",
		pathTemplate: tmpl,
	}

	limits := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("2"),
	}

	prID, err := provider.CreatePR(context.TODO(), "my-quota", "default", DirectionGrow, nil, limits)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(prID).To(Equal(101))
}

func TestUpdatePR(t *testing.T) {
	g := NewWithT(t)

	// Mock GitHub API
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	// 1. Get PR
	mux.HandleFunc("/repos/o/r/pulls/101", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"head": {"ref": "resize/branch"}}`)
	})

	// 2. List Files (Find Quota)
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `[
			{"name": "quota.yaml", "path": "managed-resources/cluster/default/quota.yaml", "type": "file"}
		]`)
	})

	// 3. Get File Content & 4. Update File
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default/quota.yaml", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			// Return content
			_, _ = fmt.Fprint(w, `{"content": "a2luZDogUmVzb3VyY2VRdW90YQptZXRhZGF0YToKICBuYW1lOiBteS1xdW90YQpzcGVjOgogIGhhcmQ6CiAgICByZXF1ZXN0cy5jcHU6IDE=", "encoding": "base64", "sha": "file-sha"}`)
		case "PUT":
			_, _ = fmt.Fprint(w, `{"commit": {"sha": "new-sha"}}`)
		}
	})

	// Setup Client
	client := github.NewClient(nil)
	serverURL, _ := url.Parse(server.URL + "/")
	client.BaseURL = serverURL
	client.UploadURL = serverURL

	tmpl := template.Must(template.New("path").Parse("managed-resources/{{ .Cluster }}/{{ .Namespace }}"))

	provider := &GitHubProvider{
		client:       client,
		owner:        "o",
		repo:         "r",
		clusterName:  "cluster",
		pathTemplate: tmpl,
	}

	limits := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("2"),
	}

	err := provider.UpdatePR(context.TODO(), 101, "my-quota", "default", nil, limits)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestLatestCheckRuns(t *testing.T) {
	run := func(id int64, appID int64, name, conclusion string) *github.CheckRun {
		return &github.CheckRun{
			ID: github.Ptr(id), Name: github.Ptr(name), App: &github.App{ID: github.Ptr(appID)},
			Status: github.Ptr("completed"), Conclusion: github.Ptr(conclusion),
		}
	}
	// A workflow with cancel-in-progress leaves superseded "cancelled" runs
	// next to the final one; only the newest run per app and name counts.
	runs := []*github.CheckRun{
		run(3, 1, "eligibility", "success"),
		run(1, 1, "eligibility", "cancelled"),
		run(2, 1, "eligibility", "cancelled"),
		run(4, 1, "lint", "success"),
		run(5, 2, "lint", "failure"), // same name from another app is a separate check
	}
	got := latestCheckRuns(runs)
	ids := make([]int64, 0, len(got))
	for _, r := range got {
		ids = append(ids, r.GetID())
	}
	if want := []int64{3, 4, 5}; fmt.Sprint(ids) != fmt.Sprint(want) {
		t.Errorf("latestCheckRuns ids = %v, want %v", ids, want)
	}
	if state := combineChecks(&github.CombinedStatus{TotalCount: github.Ptr(0)}, latestCheckRuns(runs[:4])); state != ChecksStateSuccess {
		t.Errorf("superseded cancelled runs: combineChecks = %q, want success", state)
	}
}

func TestCombineChecks(t *testing.T) {
	run := func(status, conclusion string) *github.CheckRun {
		return &github.CheckRun{Status: github.Ptr(status), Conclusion: github.Ptr(conclusion)}
	}
	statuses := func(state string, n int) *github.CombinedStatus {
		return &github.CombinedStatus{State: github.Ptr(state), TotalCount: github.Ptr(n)}
	}
	cases := []struct {
		name   string
		status *github.CombinedStatus
		runs   []*github.CheckRun
		want   string
	}{
		{"no CI at all", statuses("pending", 0), nil, ""},
		{"statuses only", statuses("success", 2), nil, "success"},
		{"status error", statuses("error", 1), nil, "failure"},
		{"runs only, all fine", statuses("pending", 0), []*github.CheckRun{run("completed", "success"), run("completed", "skipped")}, "success"},
		{"run still running", statuses("success", 1), []*github.CheckRun{run("in_progress", "")}, "pending"},
		{"run failed beats running", statuses("pending", 0), []*github.CheckRun{run("in_progress", ""), run("completed", "timed_out")}, "failure"},
		{"failed status beats running run", statuses("failure", 1), []*github.CheckRun{run("queued", "")}, "failure"},
		{"pending status, green runs", statuses("pending", 1), []*github.CheckRun{run("completed", "success")}, "pending"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := combineChecks(tc.status, tc.runs); got != tc.want {
				t.Errorf("combineChecks = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestApplyChangesToYaml_OnlyTheNamedQuota pins that a file holding several
// quotas only has the named one changed — not a quota whose name merely
// contains it, and not one of the same name in another namespace.
func TestApplyChangesToYaml_OnlyTheNamedQuota(t *testing.T) {
	g := NewWithT(t)
	content := `kind: ResourceQuota
metadata:
  name: compute-large
spec:
  hard:
    cpu: "10"
---
kind: ResourceQuota
metadata:
  name: compute
  namespace: other
spec:
  hard:
    cpu: "20"
---
kind: ResourceQuota
metadata:
  name: compute
  namespace: team-a
spec:
  hard:
    cpu: "1"
`
	got := applyChangesToYaml(content, "team-a", "compute", map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceCPU: resource.MustParse("5"),
	})
	g.Expect(got).To(ContainSubstring(`cpu: "10"`))
	g.Expect(got).To(ContainSubstring(`cpu: "20"`))
	g.Expect(got).To(ContainSubstring(`cpu: "5"`))
	g.Expect(got).NotTo(ContainSubstring(`cpu: "1"` + "\n"))

	docs, err := parseYAMLDocs(content)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(quotaDoc(docs, "team-a", "comp")).To(BeNil(), "a prefix of a name is not a match")
	g.Expect(quotaDoc(docs, "team-b", "compute")).To(BeNil(), "another namespace's quota is not a match")
}

func TestResolvePath_GitPathOverride(t *testing.T) {
	g := NewWithT(t)
	provider := &GitHubProvider{
		clusterName:  "c",
		pathTemplate: template.Must(template.New("p").Parse("managed/{{ .Cluster }}/{{ .Namespace }}")),
	}
	got, err := provider.resolvePath("ns", map[string]string{"resizer.io/git-path": "teams/a/"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal("teams/a"))

	for _, bad := range []string{"", "/etc", "..", "../other-repo", "teams/../../x"} {
		_, err := provider.resolvePath("ns", map[string]string{"resizer.io/git-path": bad})
		g.Expect(err).To(HaveOccurred(), bad)
	}

	got, err = provider.resolvePath("ns", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal("managed/c/ns"))
}

// A multi-document namespace file in the common kubectl style (sequences not
// indented under their key). Only the quota value may change: re-indenting the
// other documents made every resize PR touch unrelated RBAC and LimitRange lines.
const namespaceFile = `apiVersion: v1
kind: Namespace
metadata:
  name: demo-1
---
apiVersion: v1
kind: ResourceQuota
metadata:
  name: std-quota
  namespace: demo-1
spec:
  hard:
    limits.memory: 1Gi
    requests.cpu: 500m   # team default
    requests.storage: 1Gi
---
apiVersion: v1
kind: LimitRange
metadata:
  name: std-limits
spec:
  limits:
  - maxLimitRequestRatio:
      memory: "1"
    type: Pod
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: admin
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: someone@example.com
`

func TestApplyChangesToYaml_KeepsFormattingOfUntouchedLines(t *testing.T) {
	g := NewWithT(t)
	got := applyChangesToYaml(namespaceFile, "demo-1", "std-quota", map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("750m"),
	})
	want := strings.Replace(namespaceFile, `requests.cpu: 500m   # team default`, `requests.cpu: "750m"   # team default`, 1)
	g.Expect(got).To(Equal(want))
}

func TestApplyChangesToYaml_AppendsMissingKeyWithSameIndent(t *testing.T) {
	g := NewWithT(t)
	got := applyChangesToYaml(namespaceFile, "demo-1", "std-quota", map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceLimitsCPU:    resource.MustParse("2"),
		corev1.ResourceRequestsCPU:  resource.MustParse("750m"),
		corev1.ResourceLimitsMemory: resource.MustParse("2Gi"),
	})
	want := strings.Replace(namespaceFile,
		"    requests.cpu: 500m   # team default\n    requests.storage: 1Gi\n",
		"    requests.cpu: \"750m\"   # team default\n    requests.storage: 1Gi\n    limits.cpu: \"2\"\n", 1)
	want = strings.Replace(want, "limits.memory: 1Gi", `limits.memory: "2Gi"`, 1)
	g.Expect(got).To(Equal(want))
}

func TestApplyChangesToYaml_FlowStyleStillUpdated(t *testing.T) {
	g := NewWithT(t)
	content := "kind: ResourceQuota\nmetadata:\n  name: q\nspec:\n  hard: {cpu: \"1\", pods: \"10\"}\n"
	got := applyChangesToYaml(content, "default", "q", map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceCPU:          resource.MustParse("2"),
		corev1.ResourceLimitsMemory: resource.MustParse("1Gi"),
	})
	docs, err := parseYAMLDocs(got)
	g.Expect(err).NotTo(HaveOccurred())
	hard := mappingValue(mappingValue(quotaDoc(docs, "default", "q"), "spec"), "hard")
	g.Expect(mappingValue(hard, "cpu").Value).To(Equal("2"))
	g.Expect(mappingValue(hard, "pods").Value).To(Equal("10"))
	g.Expect(mappingValue(hard, "limits.memory").Value).To(Equal("1Gi"))
}
