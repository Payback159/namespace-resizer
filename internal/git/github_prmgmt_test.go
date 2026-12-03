package git

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// newTestProvider points a GitHubProvider at a local test server.
func newTestProvider(t *testing.T, handler http.Handler) (*GitHubProvider, func()) {
	t.Helper()
	server := httptest.NewServer(handler)

	client := github.NewClient(server.Client())
	baseURL, err := url.Parse(server.URL + "/")
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	client.BaseURL = baseURL
	client.UploadURL = baseURL

	tmpl := template.Must(template.New("path").Parse("managed-resources/{{ .Cluster }}/{{ .Namespace }}"))
	provider := &GitHubProvider{
		client:       client,
		owner:        "o",
		repo:         "r",
		clusterName:  "cluster",
		pathTemplate: tmpl,
	}
	return provider, server.Close
}

// TestFindOpenPR verifies that an open PR is matched by its resizer branch prefix.
func TestFindOpenPR(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		g.Expect(r.Method).To(Equal("GET"))
		g.Expect(r.URL.Query().Get("state")).To(Equal("open"))
		_, _ = fmt.Fprint(w, `[
			{"number": 7, "head": {"ref": "feature/unrelated"}},
			{"number": 42, "head": {"ref": "resize/cluster/grow/default/my-quota/1700000000"}}
		]`)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	// Matching namespace/quota -> returns the PR number.
	id, _, err := provider.FindOpenPR(context.TODO(), "default", "my-quota")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(id).To(Equal(42))

	// Non-matching quota -> returns 0.
	id, _, err = provider.FindOpenPR(context.TODO(), "default", "other-quota")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(id).To(Equal(0))
}

// TestFindOpenPR_ListError verifies that a list failure surfaces an error
// (so the controller does not fall through and create a duplicate PR).
func TestFindOpenPR_ListError(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	_, _, err := provider.FindOpenPR(context.TODO(), "default", "my-quota")
	g.Expect(err).To(HaveOccurred())
}

// TestUpdatePR_EditPayload verifies that PR updates only send the editable body
// field and not the full PR object (which would include head/base and be
// rejected by GitHub).
func TestUpdatePR_EditPayload(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()

	var patchBody string

	mux.HandleFunc("/repos/o/r/pulls/101", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = fmt.Fprint(w, `{"head": {"ref": "resize/branch"}}`)
		case http.MethodPatch:
			b, _ := io.ReadAll(r.Body)
			patchBody = string(b)
			_, _ = fmt.Fprint(w, `{"number": 101}`)
		}
	})

	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `[{"name": "quota.yaml", "path": "managed-resources/cluster/default/quota.yaml", "type": "file"}]`)
	})

	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default/quota.yaml", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = fmt.Fprint(w, `{"content": "a2luZDogUmVzb3VyY2VRdW90YQptZXRhZGF0YToKICBuYW1lOiBteS1xdW90YQpzcGVjOgogIGhhcmQ6CiAgICByZXF1ZXN0cy5jcHU6IDE=", "encoding": "base64", "sha": "file-sha"}`)
		case http.MethodPut:
			_, _ = fmt.Fprint(w, `{"commit": {"sha": "new-sha"}}`)
		}
	})

	provider, teardown := newTestProvider(t, mux)
	defer teardown()
	limits := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("2"),
	}

	err := provider.UpdatePR(context.TODO(), 101, "my-quota", "default", nil, limits)
	g.Expect(err).ToNot(HaveOccurred())

	// The PATCH body must contain the body field but NOT head/base, which the
	// Edit endpoint cannot accept as objects.
	g.Expect(patchBody).To(ContainSubstring(`"body"`))
	g.Expect(patchBody).ToNot(ContainSubstring(`"head"`))
	g.Expect(patchBody).ToNot(ContainSubstring(`"base"`))
}

// TestGetPRStatus_CombinedStatusError verifies that a failure fetching the
// combined commit status is surfaced instead of being silently treated as
// "no checks" (which could bypass required CI during auto-merge).
func TestGetPRStatus_CombinedStatusError(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls/789", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"state": "open", "merged": false, "head": {"sha": "abc123"}}`)
	})

	mux.HandleFunc("/repos/o/r/commits/abc123/status", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "status service unavailable", http.StatusInternalServerError)
	})

	provider, teardown := newTestProvider(t, mux)
	defer teardown()
	_, err := provider.GetPRStatus(context.TODO(), 789)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("combined status"))
}

// TestGetPRStatus_NoHeadSHA verifies that a PR without a head SHA does not call
// the status endpoint and reports empty checks.
func TestGetPRStatus_NoHeadSHA(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls/321", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"state": "open", "merged": false}`)
	})

	provider, teardown := newTestProvider(t, mux)
	defer teardown()
	status, err := provider.GetPRStatus(context.TODO(), 321)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(status.IsOpen).To(BeTrue())
	g.Expect(status.ChecksState).To(Equal(""))
	g.Expect(status.ChecksTotalCount).To(Equal(0))
}

func TestClosePR_CommentsThenCloses(t *testing.T) {
	var commented, closed bool
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/issues/42/comments",
		func(w http.ResponseWriter, r *http.Request) {
			commented = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id": 1}`)
		})
	mux.HandleFunc("/repos/o/r/pulls/42",
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				closed = true
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"number": 42, "state": "closed"}`)
		})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	err := provider.ClosePR(context.Background(), 42, "superseded by a shortage")

	if err != nil {
		t.Fatalf("ClosePR: %v", err)
	}
	if !commented {
		t.Error("no comment was posted; the reason must survive in the PR")
	}
	if !closed {
		t.Error("PR was not closed")
	}
}

// setupCreatePRRoutes registers every handler CreatePR needs before it
// reaches the labelling step: repo lookup, base ref, branch creation, the
// quota file listing/get/put, and PR creation itself, which returns PR 101.
func setupCreatePRRoutes(g *WithT, mux *http.ServeMux) {
	mux.HandleFunc("/repos/o/r", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"default_branch": "main"}`)
	})
	mux.HandleFunc("/repos/o/r/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"object": {"sha": "base-sha"}}`)
	})
	mux.HandleFunc("/repos/o/r/git/refs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"ref": "refs/heads/new-branch"}`)
	})
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `[
			{"name": "quota.yaml", "path": "managed-resources/cluster/default/quota.yaml", "type": "file"}
		]`)
	})
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default/quota.yaml", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = fmt.Fprint(w, `{"content": "a2luZDogUmVzb3VyY2VRdW90YQptZXRhZGF0YToKICBuYW1lOiBteS1xdW90YQpzcGVjOgogIGhhcmQ6CiAgICByZXF1ZXN0cy5jcHU6IDE=", "encoding": "base64", "sha": "file-sha"}`)
		case http.MethodPut:
			_, _ = fmt.Fprint(w, `{"commit": {"sha": "new-sha"}}`)
		}
	})
	mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		g.Expect(r.Method).To(Equal(http.MethodPost))
		_, _ = fmt.Fprint(w, `{"number": 101, "state": "open"}`)
	})
}

func createPRLimits() map[corev1.ResourceName]resource.Quantity {
	return map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceRequestsCPU: resource.MustParse("2"),
	}
}

// TestCreatePR_AttachesDirectionLabel is the assertion the label handler in
// TestCreatePR never made: that the direction actually reaches GitHub as a
// label, for both directions.
func TestCreatePR_AttachesDirectionLabel(t *testing.T) {
	cases := []struct {
		name      string
		direction string
		wantLabel string
	}{
		{"shrink", DirectionShrink, "resizer/direction:shrink"},
		{"grow", DirectionGrow, "resizer/direction:grow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var gotBody []byte
			mux := http.NewServeMux()
			setupCreatePRRoutes(g, mux)
			mux.HandleFunc("/repos/o/r/issues/101/labels", func(w http.ResponseWriter, r *http.Request) {
				var err error
				gotBody, err = io.ReadAll(r.Body)
				g.Expect(err).ToNot(HaveOccurred())
				_, _ = fmt.Fprint(w, `[]`)
			})
			provider, teardown := newTestProvider(t, mux)
			defer teardown()

			prID, err := provider.CreatePR(context.Background(), "my-quota", "default", tc.direction, nil, createPRLimits())

			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(prID).To(Equal(101))
			g.Expect(string(gotBody)).To(ContainSubstring(tc.wantLabel))
		})
	}
}

// TestCreatePR_LabelFailureIsNotFatal pins that labels are audit-only: the
// direction lives in the branch name, so a failed label must neither fail
// nor close the pull request, in either direction.
func TestCreatePR_LabelFailureIsNotFatal(t *testing.T) {
	original := labelRetryBackoff
	labelRetryBackoff = 0
	t.Cleanup(func() { labelRetryBackoff = original })

	for _, direction := range []string{DirectionGrow, DirectionShrink} {
		t.Run(direction, func(t *testing.T) {
			g := NewWithT(t)
			var closeCalled bool
			mux := http.NewServeMux()
			setupCreatePRRoutes(g, mux)
			mux.HandleFunc("/repos/o/r/issues/101/labels", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			mux.HandleFunc("/repos/o/r/pulls/101", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					closeCalled = true
				}
				_, _ = fmt.Fprint(w, `{"number": 101, "state": "open"}`)
			})
			provider, teardown := newTestProvider(t, mux)
			defer teardown()

			prID, err := provider.CreatePR(context.Background(), "my-quota", "default", direction, nil, createPRLimits())

			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(prID).To(Equal(101))
			g.Expect(closeCalled).To(BeFalse())
		})
	}
}

// TestCreatePR_RoundTripsThroughFindOpenPR verifies that the branch CreatePR
// writes is the one FindOpenPR recovers, with its direction, and that title
// and body name the cluster so reviewers can tell instances apart.
func TestCreatePR_RoundTripsThroughFindOpenPR(t *testing.T) {
	for _, direction := range []string{DirectionGrow, DirectionShrink} {
		t.Run(direction, func(t *testing.T) {
			g := NewWithT(t)
			var created struct {
				Head  string `json:"head"`
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			mux := http.NewServeMux()
			setupCreatePRRoutes(g, mux)
			// Method patterns take precedence over setupCreatePRRoutes' handler.
			mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(json.Unmarshal(body, &created)).To(Succeed())
				_, _ = fmt.Fprint(w, `{"number": 101, "state": "open"}`)
			})
			mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `[{"number": 101, "head": {"ref": %q}}]`, created.Head)
			})
			mux.HandleFunc("/repos/o/r/issues/101/labels", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, `[]`)
			})
			provider, teardown := newTestProvider(t, mux)
			defer teardown()

			_, err := provider.CreatePR(context.Background(), "my-quota", "default", direction, nil, createPRLimits())
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(created.Head).To(HavePrefix("resize/cluster/" + direction + "/default/my-quota/"))
			g.Expect(created.Title).To(HavePrefix("[cluster] "))
			g.Expect(created.Body).To(ContainSubstring("**Cluster:** `cluster`"))

			id, gotDirection, err := provider.FindOpenPR(context.Background(), "default", "my-quota")
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(id).To(Equal(101))
			g.Expect(gotDirection).To(Equal(direction))
		})
	}
}

// TestFindOpenPR_IgnoresOtherClustersAndClusterlessBranches is the
// multi-cluster case: two clusters share one repository and both have
// namespace "team-a" with quota "compute". A pull request another cluster
// opened, or one whose branch predates the cluster segment and so cannot be
// attributed, must not be adopted — adopting it is what made the clusters
// overwrite, merge and close each other's pull requests.
func TestFindOpenPR_IgnoresOtherClustersAndClusterlessBranches(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `[
			{"number": 1, "head": {"ref": "resize/other-cluster/grow/team-a/compute/1700000000"}},
			{"number": 2, "head": {"ref": "resize/grow/team-a/compute/1700000000"}},
			{"number": 3, "head": {"ref": "resize/team-a-compute-1700000000"}},
			{"number": 4, "head": {"ref": "resize/cluster/shrink/team-a/compute/1700000000"}}
		]`)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	id, direction, err := provider.FindOpenPR(context.Background(), "team-a", "compute")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(id).To(Equal(4))
	g.Expect(direction).To(Equal(DirectionShrink))
}

// TestFindOpenPR_QuotaNameIsNotMatchedAsAPrefix pins the trailing "/" on the
// branch prefixes. Without it, quota "compute" would match a branch
// belonging to quota "compute2", and the controller would adopt and then
// rewrite a different quota's pull request.
func TestFindOpenPR_QuotaNameIsNotMatchedAsAPrefix(t *testing.T) {
	g := NewWithT(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `[
			{"number": 300, "head": {"ref": "resize/cluster/grow/team/compute2/1700000000"}}
		]`)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	id, _, err := provider.FindOpenPR(context.Background(), "team", "compute")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(id).To(Equal(0),
		"quota compute must not match a branch belonging to quota compute2")

	// The namespace is guarded the same way.
	id, _, err = provider.FindOpenPR(context.Background(), "tea", "compute2")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(id).To(Equal(0), "namespace tea must not match a branch belonging to namespace team")

	id, _, err = provider.FindOpenPR(context.Background(), "team", "compute2")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(id).To(Equal(300))
}

// TestMergePR_PinsHeadSHA verifies that a merge is pinned to the checked
// commit, so GitHub rejects it if anyone pushed in between, and that a merge
// without a SHA is refused instead of merging whatever the head is now.
func TestMergePR_PinsHeadSHA(t *testing.T) {
	g := NewWithT(t)

	var gotSHA string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/pulls/5/merge", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			SHA string `json:"sha"`
		}
		body, err := io.ReadAll(r.Body)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(json.Unmarshal(body, &payload)).To(Succeed())
		gotSHA = payload.SHA
		_, _ = fmt.Fprint(w, `{"merged": true}`)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	g.Expect(provider.MergePR(context.Background(), 5, "abc123", "squash")).To(Succeed())
	g.Expect(gotSHA).To(Equal("abc123"))

	gotSHA = ""
	g.Expect(provider.MergePR(context.Background(), 5, "", "squash")).ToNot(Succeed())
	g.Expect(gotSHA).To(BeEmpty(), "no merge request may be sent without a SHA")
}

// TestCreatePR_MissingFileCreatesNoBranch pins that a missing quota file —
// retried every minute by the controller — no longer leaves a branch behind
// on every attempt.
func TestCreatePR_MissingFileCreatesNoBranch(t *testing.T) {
	g := NewWithT(t)
	var refsCreated int
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"default_branch": "main"}`)
	})
	mux.HandleFunc("/repos/o/r/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"object": {"sha": "base-sha"}}`)
	})
	mux.HandleFunc("/repos/o/r/git/refs", func(w http.ResponseWriter, r *http.Request) {
		refsCreated++
	})
	mux.HandleFunc("/repos/o/r/contents/managed-resources/cluster/default", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	_, err := provider.CreatePR(context.Background(), "my-quota", "default", DirectionGrow, nil, createPRLimits())
	g.Expect(err).To(MatchError(ErrFileNotFound))
	g.Expect(refsCreated).To(Equal(0))
}

// TestCreatePR_FailedPRCreationDeletesBranch pins that a branch whose pull
// request could not be opened is removed again instead of being orphaned.
func TestCreatePR_FailedPRCreationDeletesBranch(t *testing.T) {
	g := NewWithT(t)
	var deleted string
	mux := http.NewServeMux()
	setupCreatePRRoutes(g, mux)
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
	})
	mux.HandleFunc("DELETE /repos/o/r/git/refs/", func(w http.ResponseWriter, r *http.Request) {
		deleted = strings.TrimPrefix(r.URL.Path, "/repos/o/r/git/refs/")
		w.WriteHeader(http.StatusNoContent)
	})
	provider, teardown := newTestProvider(t, mux)
	defer teardown()

	_, err := provider.CreatePR(context.Background(), "my-quota", "default", DirectionGrow, nil, createPRLimits())
	g.Expect(err).To(HaveOccurred())
	g.Expect(deleted).To(HavePrefix("heads/resize/cluster/grow/default/my-quota/"))
}
