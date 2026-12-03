package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v75/github"
	"golang.org/x/oauth2"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var ErrFileNotFound = errors.New("file not found")

// GitHub pull request mergeable_state values that the auto-merge logic checks.
const (
	MergeableStateClean   = "clean"
	MergeableStateBlocked = "blocked"
	// ChecksStateSuccess is the GitHub combined commit status "success" state.
	ChecksStateSuccess = "success"
	ChecksStatePending = "pending"
	ChecksStateFailure = "failure"
)

// Pull request directions. They are persisted as a GitHub label so an
// orphaned PR can be classified without any local state.
const (
	DirectionGrow   = "grow"
	DirectionShrink = "shrink"

	labelManaged         = "resizer/managed"
	labelDirectionPrefix = "resizer/direction:"
)

type Provider interface {
	GetPRStatus(ctx context.Context, prID int) (*PRStatus, error)
	// MergePR merges the pull request only if its head is still headSHA, so a
	// commit pushed after the status check cannot be merged unchecked.
	MergePR(ctx context.Context, prID int, headSHA, method string) error
	CreatePR(ctx context.Context, quotaName, namespace, direction string,
		annotations map[string]string,
		newLimits map[corev1.ResourceName]resource.Quantity) (int, error)
	UpdatePR(ctx context.Context, prID int, quotaName, namespace string,
		annotations map[string]string,
		newLimits map[corev1.ResourceName]resource.Quantity) error
	// FindOpenPR returns the number and the direction of an existing open PR
	// that this cluster's resizer opened for namespace/quota, or 0 and an
	// empty direction if none exists.
	FindOpenPR(ctx context.Context, namespace, quotaName string) (int, string, error)
	// ClosePR posts comment on the pull request and then closes it without
	// merging.
	ClosePR(ctx context.Context, prID int, comment string) error
}

type PRStatus struct {
	IsOpen           bool
	IsMerged         bool
	Mergeable        bool
	MergeableState   string
	ChecksState      string
	ChecksTotalCount int
	// CreatedAt is when the pull request was opened. The shrink TTL is
	// measured against it.
	CreatedAt time.Time
	// HeadSHA is the commit the status above was computed for.
	HeadSHA string
}

type GitHubProvider struct {
	client       *github.Client
	owner        string
	repo         string
	clusterName  string
	pathTemplate *template.Template
}

func NewGitHubProvider(token, owner, repo, clusterName, pathTmpl string) *GitHubProvider {
	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: token},
	)
	tc := oauth2.NewClient(context.Background(), ts)

	tmpl := template.Must(template.New("path").Parse(pathTmpl))

	return &GitHubProvider{
		client:       github.NewClient(tc),
		owner:        owner,
		repo:         repo,
		clusterName:  clusterName,
		pathTemplate: tmpl,
	}
}

func NewGitHubAppProvider(appID, installationID int64, privateKey []byte, owner, repo, clusterName, pathTmpl string) (*GitHubProvider, error) {
	itr, err := ghinstallation.New(http.DefaultTransport, appID, installationID, privateKey)
	if err != nil {
		return nil, err
	}

	tmpl, err := template.New("path").Parse(pathTmpl)
	if err != nil {
		return nil, err
	}

	return &GitHubProvider{
		client:       github.NewClient(&http.Client{Transport: itr}),
		owner:        owner,
		repo:         repo,
		clusterName:  clusterName,
		pathTemplate: tmpl,
	}, nil
}

func (g *GitHubProvider) resolvePath(namespace string, annotations map[string]string) (string, error) {
	// 1. Check Annotation Override
	//
	// Whoever may annotate the namespace decides where the controller
	// commits, so the path must at least stay a plain relative repository
	// path. It can still point at any directory in the repository, other
	// clusters' included: restrict who may annotate namespaces accordingly.
	if val, ok := annotations["resizer.io/git-path"]; ok {
		clean := path.Clean(val)
		if val == "" || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return "", fmt.Errorf("invalid resizer.io/git-path %q: must be a relative path inside the repository", val)
		}
		return clean, nil
	}

	// 2. Use Template
	data := struct {
		Cluster   string
		Namespace string
	}{
		Cluster:   g.clusterName,
		Namespace: namespace,
	}

	var buf bytes.Buffer
	if err := g.pathTemplate.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (g *GitHubProvider) GetPRStatus(ctx context.Context, prID int) (*PRStatus, error) {
	pr, _, err := g.client.PullRequests.Get(ctx, g.owner, g.repo, prID)
	if err != nil {
		return nil, err
	}

	var checksState string
	var checksTotalCount int
	if sha := pr.GetHead().GetSHA(); sha != "" {
		status, _, err := g.client.Repositories.GetCombinedStatus(ctx, g.owner, g.repo, sha, nil)
		if err != nil {
			// Do not silently swallow this error: a failed status lookup would leave
			// checksTotalCount at 0, which the auto-merge logic interprets as "no CI"
			// and could bypass required checks. Surface it so the caller can retry.
			return nil, fmt.Errorf("failed to get combined status for PR %d: %w", prID, err)
		}
		// GitHub Actions and other GitHub Apps report check runs, which the
		// combined status does not include. Without them an Actions-only
		// repository looks like one with no CI at all.
		runs, err := g.listCheckRuns(ctx, sha)
		if err != nil {
			return nil, fmt.Errorf("failed to list check runs for PR %d: %w", prID, err)
		}
		runs = latestCheckRuns(runs)
		checksTotalCount = status.GetTotalCount() + len(runs)
		checksState = combineChecks(status, runs)
	}

	return &PRStatus{
		IsOpen:           pr.GetState() == "open",
		IsMerged:         pr.GetMerged(),
		Mergeable:        pr.GetMergeable(),
		MergeableState:   pr.GetMergeableState(),
		ChecksState:      checksState,
		ChecksTotalCount: checksTotalCount,
		CreatedAt:        pr.GetCreatedAt().Time,
		HeadSHA:          pr.GetHead().GetSHA(),
	}, nil
}

func (g *GitHubProvider) listCheckRuns(ctx context.Context, sha string) ([]*github.CheckRun, error) {
	opts := &github.ListCheckRunsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	var all []*github.CheckRun
	for {
		res, resp, err := g.client.Checks.ListCheckRunsForRef(ctx, g.owner, g.repo, sha, opts)
		if err != nil {
			return nil, err
		}
		all = append(all, res.CheckRuns...)
		if resp.NextPage == 0 {
			return all, nil
		}
		opts.Page = resp.NextPage
	}
}

// latestCheckRuns keeps only the newest run (highest ID) per app and check
// name, like GitHub's branch protection does. Re-runs and workflows with
// cancel-in-progress leave superseded runs (often "cancelled") on the same
// SHA; counting them would block auto-merge although the final run passed.
// The input order is preserved for the runs that remain.
func latestCheckRuns(runs []*github.CheckRun) []*github.CheckRun {
	type key struct {
		app  int64
		name string
	}
	newest := make(map[key]int64, len(runs))
	for _, run := range runs {
		k := key{run.GetApp().GetID(), run.GetName()}
		if id, ok := newest[k]; !ok || run.GetID() > id {
			newest[k] = run.GetID()
		}
	}
	latest := make([]*github.CheckRun, 0, len(newest))
	for _, run := range runs {
		if newest[key{run.GetApp().GetID(), run.GetName()}] == run.GetID() {
			latest = append(latest, run)
		}
	}
	return latest
}

// combineChecks folds commit statuses and check runs into one state:
// failure beats pending beats success. It returns "" when there is no CI.
func combineChecks(status *github.CombinedStatus, runs []*github.CheckRun) string {
	state := ""
	if status.GetTotalCount() > 0 {
		state = status.GetState() // success, pending, failure or error
		if state == "error" {
			state = ChecksStateFailure
		}
	}
	for _, run := range runs {
		switch {
		case run.GetStatus() != "completed":
			if state != ChecksStateFailure {
				state = ChecksStatePending
			}
		case run.GetConclusion() == ChecksStateSuccess || run.GetConclusion() == "neutral" ||
			run.GetConclusion() == "skipped":
			if state == "" {
				state = ChecksStateSuccess
			}
		default:
			state = ChecksStateFailure
		}
	}
	return state
}

func (g *GitHubProvider) MergePR(ctx context.Context, prID int, headSHA, method string) error {
	if headSHA == "" {
		// Without a SHA GitHub merges whatever the head is now.
		return fmt.Errorf("refusing to merge PR %d without a head SHA", prID)
	}
	if method == "" {
		method = "squash"
	}
	_, _, err := g.client.PullRequests.Merge(ctx, g.owner, g.repo, prID, "Auto-merge by Namespace Resizer", &github.PullRequestOptions{
		MergeMethod: method,
		SHA:         headSHA,
	})
	return err
}

func (g *GitHubProvider) CreatePR(ctx context.Context, quotaName, namespace, direction string, annotations map[string]string, newLimits map[corev1.ResourceName]resource.Quantity) (int, error) {
	// 1. Get default branch ref
	repo, _, err := g.client.Repositories.Get(ctx, g.owner, g.repo)
	if err != nil {
		return 0, fmt.Errorf("failed to get repo: %w", err)
	}
	baseRef, _, err := g.client.Git.GetRef(ctx, g.owner, g.repo, "refs/heads/"+repo.GetDefaultBranch())
	if err != nil {
		return 0, fmt.Errorf("failed to get base ref: %w", err)
	}

	baseSHA := baseRef.Object.GetSHA()

	// 2. Find the file and compute the change on the base commit, before
	// any branch exists: a missing file is retried every minute, and doing
	// this after creating the branch left one dead branch behind per retry.
	basePath, err := g.resolvePath(namespace, annotations)
	if err != nil {
		return 0, fmt.Errorf("failed to resolve path: %w", err)
	}
	targetFile, fileContent, err := g.findQuotaFile(ctx, basePath, baseSHA, namespace, quotaName)
	if err != nil {
		return 0, fmt.Errorf("failed to find quota file in %s: %w", basePath, err)
	}
	content, err := fileContent.GetContent()
	if err != nil {
		return 0, err
	}
	newContent := applyChangesToYaml(content, namespace, quotaName, newLimits)
	if newContent == content {
		return 0, fmt.Errorf("quota %s in %s: no editable spec.hard found", quotaName, targetFile)
	}

	// 3. Create new branch
	//
	// The branch name carries cluster and direction. It is created atomically
	// with the pull request (this same call), so unlike a label — a separate
	// API call that can fail on its own, and is capped at 50 characters — it
	// can never drift from what the pull request actually does. The cluster
	// segment is what keeps several clusters that share one repository from
	// adopting each other's pull requests (see FindOpenPR). Kubernetes object
	// names and the validated cluster name cannot contain "/", so the
	// segments cannot run into each other.
	branchName := g.branchPrefix(direction, namespace, quotaName) +
		strconv.FormatInt(time.Now().Unix(), 10)
	newRef := github.CreateRef{
		Ref: "refs/heads/" + branchName,
		SHA: baseSHA,
	}
	if _, _, err := g.client.Git.CreateRef(ctx, g.owner, g.repo, newRef); err != nil {
		return 0, fmt.Errorf("failed to create branch: %w", err)
	}
	// Until the pull request exists, nothing would ever find this branch
	// again, so any failure from here on removes it.
	prCreated := false
	defer func() {
		if prCreated {
			return
		}
		if _, err := g.client.Git.DeleteRef(ctx, g.owner, g.repo, "refs/heads/"+branchName); err != nil {
			log.FromContext(ctx).Error(err, "failed to delete branch of failed PR creation", "branch", branchName)
		}
	}()

	// 4. Commit changes
	opts := &github.RepositoryContentFileOptions{
		Message:   github.Ptr(fmt.Sprintf("chore(%s): resize quota %s", namespace, quotaName)),
		Content:   []byte(newContent),
		SHA:       fileContent.SHA,
		Branch:    github.Ptr(branchName),
		Committer: &github.CommitAuthor{Name: github.Ptr("Namespace Resizer"), Email: github.Ptr("bot@resizer.io")},
	}
	_, _, err = g.client.Repositories.UpdateFile(ctx, g.owner, g.repo, targetFile, opts)
	if err != nil {
		return 0, fmt.Errorf("failed to commit file: %w", err)
	}

	// 5. Create PR
	verb := "Resize"
	if direction == DirectionShrink {
		verb = "Shrink"
	}
	title := fmt.Sprintf("[%s] %s Quota %s in %s", g.clusterName, verb, quotaName, namespace)
	newPR := &github.NewPullRequest{
		Title:               github.Ptr(title),
		Head:                github.Ptr(branchName),
		Base:                github.Ptr(repo.GetDefaultBranch()),
		Body:                github.Ptr(generatePRBody(g.clusterName, namespace, quotaName, direction, newLimits)),
		MaintainerCanModify: github.Ptr(true),
	}

	pr, _, err := g.client.PullRequests.Create(ctx, g.owner, g.repo, newPR)
	if err != nil {
		return 0, fmt.Errorf("failed to create PR: %w", err)
	}
	prCreated = true

	// 6. Add Labels
	labels := []string{
		labelManaged,
		fmt.Sprintf("resizer/ns:%s", namespace),
		labelDirectionPrefix + direction,
	}
	if err := g.addLabels(ctx, pr.GetNumber(), labels); err != nil {
		// The labels are an audit aid only: direction and ownership are read
		// from the branch name, so a missing label changes no behaviour.
		log.FromContext(ctx).Error(err, "failed to label pull request",
			"pr", pr.GetNumber(), "direction", direction)
	}

	return pr.GetNumber(), nil
}

// labelAttempts is how often CreatePR tries to attach the labels before it
// treats the failure as final.
const labelAttempts = 3

// labelRetryBackoff is a variable so tests can zero it.
var labelRetryBackoff = 500 * time.Millisecond

func (g *GitHubProvider) addLabels(ctx context.Context, prNumber int, labels []string) error {
	var err error
	for attempt := 1; attempt <= labelAttempts; attempt++ {
		if _, _, err = g.client.Issues.AddLabelsToIssue(
			ctx, g.owner, g.repo, prNumber, labels); err == nil {
			return nil
		}
		if attempt == labelAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("labelling PR %d cancelled: %w", prNumber, ctx.Err())
		case <-time.After(labelRetryBackoff):
		}
	}
	return fmt.Errorf("failed to label PR %d after %d attempts: %w",
		prNumber, labelAttempts, err)
}

func (g *GitHubProvider) UpdatePR(ctx context.Context, prID int, quotaName, namespace string, annotations map[string]string, newLimits map[corev1.ResourceName]resource.Quantity) error {
	// 1. Get PR to find the branch
	pr, _, err := g.client.PullRequests.Get(ctx, g.owner, g.repo, prID)
	if err != nil {
		return err
	}

	branchName := pr.Head.GetRef()

	// 2. Find file again
	basePath, err := g.resolvePath(namespace, annotations)
	if err != nil {
		return err
	}

	targetFile, fileContent, err := g.findQuotaFile(ctx, basePath, branchName, namespace, quotaName)
	if err != nil {
		return err
	}

	content, err := fileContent.GetContent()
	if err != nil {
		return err
	}

	// 3. Apply new changes
	newContent := applyChangesToYaml(content, namespace, quotaName, newLimits)

	// Check if content actually changed to avoid empty commits
	if newContent == content {
		return nil
	}

	// 4. Commit update
	opts := &github.RepositoryContentFileOptions{
		Message:   github.Ptr(fmt.Sprintf("chore(%s): update quota resize %s", namespace, quotaName)),
		Content:   []byte(newContent),
		SHA:       fileContent.SHA,
		Branch:    github.Ptr(branchName),
		Committer: &github.CommitAuthor{Name: github.Ptr("Namespace Resizer"), Email: github.Ptr("bot@resizer.io")},
	}
	_, _, err = g.client.Repositories.UpdateFile(ctx, g.owner, g.repo, targetFile, opts)
	if err != nil {
		return fmt.Errorf("failed to update file: %w", err)
	}

	// 5. Update PR Body
	// Only send the fields we intend to change. Passing the full PR object
	// returned by Get would also marshal head/base/state, which the Edit endpoint
	// rejects (422) because base must be a branch name, not an object.
	// Only a grow decision ever rewrites a pull request (see handleActivePR).
	newBody := generatePRBody(g.clusterName, namespace, quotaName, DirectionGrow, newLimits)
	update := &github.PullRequest{Body: github.Ptr(newBody)}
	_, _, err = g.client.PullRequests.Edit(ctx, g.owner, g.repo, prID, update)
	if err != nil {
		return fmt.Errorf("failed to update PR body: %w", err)
	}

	return nil
}

// branchPrefix is the head-branch prefix of every pull request this cluster
// opens for namespace/quota in the given direction. The trailing "/" keeps
// quota "compute" from matching quota "compute2".
func (g *GitHubProvider) branchPrefix(direction, namespace, quotaName string) string {
	return fmt.Sprintf("resize/%s/%s/%s/%s/", g.clusterName, direction, namespace, quotaName)
}

// FindOpenPR lists open pull requests and returns the number and direction of
// the one whose head branch this cluster created for namespace/quota (see
// CreatePR). Returns 0 and an empty direction if none exists.
//
// Only branches carrying this cluster's name are matched. Branches from
// before the cluster segment existed are deliberately ignored: nothing in
// them says which cluster opened them, and when several clusters share one
// repository, adopting one would hand another cluster's pull request to this
// one to update, merge or close. Pull requests already recorded in a lease
// are unaffected; this lookup only recovers ones whose lease write was lost.
func (g *GitHubProvider) FindOpenPR(ctx context.Context, namespace, quotaName string) (int, string, error) {
	growPrefix := g.branchPrefix(DirectionGrow, namespace, quotaName)
	shrinkPrefix := g.branchPrefix(DirectionShrink, namespace, quotaName)
	opts := &github.PullRequestListOptions{
		State:       "open",
		ListOptions: github.ListOptions{PerPage: 100},
	}

	for {
		prs, resp, err := g.client.PullRequests.List(ctx, g.owner, g.repo, opts)
		if err != nil {
			return 0, "", fmt.Errorf("failed to list pull requests: %w", err)
		}
		for _, pr := range prs {
			ref := pr.GetHead().GetRef()
			switch {
			case strings.HasPrefix(ref, growPrefix):
				return pr.GetNumber(), DirectionGrow, nil
			case strings.HasPrefix(ref, shrinkPrefix):
				return pr.GetNumber(), DirectionShrink, nil
			}
		}
		if resp.NextPage == 0 {
			return 0, "", nil
		}
		opts.Page = resp.NextPage
	}
}

// ClosePR records why the pull request is being abandoned and then closes it.
// The comment is posted first: if closing fails the reason is still visible,
// whereas a closed PR with no explanation is confusing for reviewers.
func (g *GitHubProvider) ClosePR(ctx context.Context, prID int, comment string) error {
	body := &github.IssueComment{Body: github.Ptr(comment)}
	if _, _, err := g.client.Issues.CreateComment(
		ctx, g.owner, g.repo, prID, body); err != nil {
		return fmt.Errorf("failed to comment on PR %d: %w", prID, err)
	}

	update := &github.PullRequest{State: github.Ptr("closed")}
	if _, _, err := g.client.PullRequests.Edit(
		ctx, g.owner, g.repo, prID, update); err != nil {
		return fmt.Errorf("failed to close PR %d: %w", prID, err)
	}
	return nil
}

func (g *GitHubProvider) findQuotaFile(ctx context.Context, basePath, ref, namespace, quotaName string) (string, *github.RepositoryContent, error) {
	// List files in directory
	_, dirContent, _, err := g.client.Repositories.GetContents(ctx, g.owner, g.repo, basePath, &github.RepositoryContentGetOptions{Ref: ref})
	if err != nil {
		// Check if it's a 404
		var ghErr *github.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound {
			return "", nil, fmt.Errorf("%w: %v", ErrFileNotFound, err)
		}
		return "", nil, err
	}

	for _, file := range dirContent {
		if file.GetType() != "file" {
			continue
		}
		if !strings.HasSuffix(file.GetName(), ".yaml") && !strings.HasSuffix(file.GetName(), ".yml") {
			continue
		}

		// Read file content to check if it contains the Quota
		fc, _, _, err := g.client.Repositories.GetContents(ctx, g.owner, g.repo, file.GetPath(), &github.RepositoryContentGetOptions{Ref: ref})
		if err != nil {
			continue
		}

		content, err := fc.GetContent()
		if err != nil {
			continue
		}

		// A substring check would let quota "compute" claim the file of
		// "compute-large"; only an exact ResourceQuota match counts.
		docs, err := parseYAMLDocs(content)
		if err != nil {
			continue
		}
		if quotaDoc(docs, namespace, quotaName) != nil {
			return file.GetPath(), fc, nil
		}
	}

	return "", nil, fmt.Errorf("%w: quota %s not found in %s", ErrFileNotFound, quotaName, basePath)
}

// Helper functions

func generatePRBody(cluster, ns, quota, direction string, limits map[corev1.ResourceName]resource.Quantity) string {
	verb := "increase"
	if direction == DirectionShrink {
		verb = "decrease"
	}
	var sb strings.Builder
	_, _ = fmt.Fprintf(&sb, "### Quota Resize Recommendation for `%s` in `%s`\n\n", quota, ns)
	_, _ = fmt.Fprintf(&sb, "**Cluster:** `%s`\n\n", cluster)
	_, _ = fmt.Fprintf(&sb, "The Namespace Resizer Controller detected a need to %s the following limits:\n\n", verb)
	sb.WriteString("| Resource | New Limit |\n")
	sb.WriteString("| :--- | :--- |\n")
	for res, qty := range limits {
		_, _ = fmt.Fprintf(&sb, "| %s | %s |\n", res, qty.String())
	}
	sb.WriteString("\n\n*Generated automatically by Namespace Resizer*")
	return sb.String()
}

func parseYAMLDocs(content string) ([]*yaml.Node, error) {
	decoder := yaml.NewDecoder(strings.NewReader(content))
	var nodes []*yaml.Node
	for {
		var node yaml.Node
		if err := decoder.Decode(&node); err != nil {
			if err == io.EOF {
				return nodes, nil
			}
			return nil, err
		}
		nodes = append(nodes, &node)
	}
}

// mappingValue returns the value node for key in a mapping (or a document
// wrapping one), or nil.
func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		return mappingValue(n.Content[0], key)
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
	}
	return nil
}

// quotaDoc returns the document that defines ResourceQuota quotaName. A
// document that names a different namespace does not count; one with no
// namespace does, since it takes the namespace it is applied to.
func quotaDoc(docs []*yaml.Node, namespace, quotaName string) *yaml.Node {
	for _, doc := range docs {
		if kind := mappingValue(doc, "kind"); kind == nil || kind.Value != "ResourceQuota" {
			continue
		}
		meta := mappingValue(doc, "metadata")
		if name := mappingValue(meta, "name"); name == nil || name.Value != quotaName {
			continue
		}
		if ns := mappingValue(meta, "namespace"); ns != nil && ns.Value != namespace {
			continue
		}
		return doc
	}
	return nil
}

// applyChangesToYaml sets the given limits on ResourceQuota quotaName and
// leaves every other document — including other quotas in the same file —
// untouched. It edits only the affected lines of the original text, so the
// formatting and comments of everything else survive byte for byte; if that
// is not possible (e.g. a flow-style mapping) it re-encodes the file. On any
// parse or encode problem it returns content unchanged.
func applyChangesToYaml(content, namespace, quotaName string, limits map[corev1.ResourceName]resource.Quantity) string {
	nodes, err := parseYAMLDocs(content)
	if err != nil {
		return content
	}
	hardNode := quotaHard(nodes, namespace, quotaName)
	if hardNode == nil {
		return content
	}
	if patched, ok := patchQuotaLines(content, hardNode, limits); ok && quotaHasLimits(patched, namespace, quotaName, limits) {
		return patched
	}
	return reencodeWithLimits(content, nodes, hardNode, limits)
}

func quotaHard(nodes []*yaml.Node, namespace, quotaName string) *yaml.Node {
	hardNode := mappingValue(mappingValue(quotaDoc(nodes, namespace, quotaName), "spec"), "hard")
	if hardNode == nil || hardNode.Kind != yaml.MappingNode {
		return nil
	}
	return hardNode
}

// patchQuotaLines replaces the matching values in place and appends missing
// keys after the last entry, indented like the first key. It reports false
// when the mapping is not a plain block mapping of one-line scalars.
func patchQuotaLines(content string, hardNode *yaml.Node, limits map[corev1.ResourceName]resource.Quantity) (string, bool) {
	if hardNode.Style&yaml.FlowStyle != 0 || len(hardNode.Content) == 0 {
		return "", false
	}
	for _, n := range hardNode.Content {
		if n.Kind != yaml.ScalarNode || n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
			return "", false
		}
	}
	lines := strings.Split(content, "\n")
	var missing []string
	for res, qty := range limits {
		found := false
		for i := 0; i+1 < len(hardNode.Content); i += 2 {
			if !matchesResourceKey(hardNode.Content[i].Value, res) {
				continue
			}
			found = true
			v := hardNode.Content[i+1]
			if v.Line < 1 || v.Line > len(lines) {
				return "", false
			}
			line := []rune(lines[v.Line-1])
			start := v.Column - 1
			end := scalarEnd(line, start)
			if end < 0 {
				return "", false
			}
			lines[v.Line-1] = string(line[:start]) + `"` + qty.String() + `"` + string(line[end:])
		}
		if !found {
			missing = append(missing, string(res)+`: "`+qty.String()+`"`)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing) // map order is random; keep PR diffs stable
		indent := strings.Repeat(" ", hardNode.Content[0].Column-1)
		last := hardNode.Content[len(hardNode.Content)-1].Line // 1-based, so it is the insert index
		if last < 1 || last > len(lines) {
			return "", false
		}
		added := make([]string, 0, len(missing))
		for _, m := range missing {
			added = append(added, indent+m)
		}
		lines = append(lines[:last], append(added, lines[last:]...)...)
	}
	return strings.Join(lines, "\n"), true
}

// scalarEnd returns the index just past the one-line scalar starting at
// start: the closing quote for quoted scalars, otherwise the last non-blank
// character before an inline comment or the end of the line. -1 if unsure.
func scalarEnd(line []rune, start int) int {
	if start < 0 || start >= len(line) {
		return -1
	}
	if q := line[start]; q == '"' || q == '\'' {
		for i := start + 1; i < len(line); i++ {
			if q == '"' && line[i] == '\\' {
				i++
				continue
			}
			if line[i] == q {
				if q == '\'' && i+1 < len(line) && line[i+1] == '\'' {
					i++ // '' is an escaped quote in single-quoted scalars
					continue
				}
				return i + 1
			}
		}
		return -1
	}
	end := len(line)
	for i := start; i < len(line); i++ {
		if line[i] == '#' && i > start && (line[i-1] == ' ' || line[i-1] == '\t') {
			end = i
			break
		}
	}
	for end > start && (line[end-1] == ' ' || line[end-1] == '\t' || line[end-1] == '\r') {
		end--
	}
	if end == start {
		return -1
	}
	return end
}

// quotaHasLimits re-parses patched content and checks that the quota carries
// exactly the requested values, guarding the line-based edit.
func quotaHasLimits(content, namespace, quotaName string, limits map[corev1.ResourceName]resource.Quantity) bool {
	nodes, err := parseYAMLDocs(content)
	if err != nil {
		return false
	}
	hardNode := quotaHard(nodes, namespace, quotaName)
	if hardNode == nil {
		return false
	}
	for res, qty := range limits {
		matched := false
		for i := 0; i+1 < len(hardNode.Content); i += 2 {
			if matchesResourceKey(hardNode.Content[i].Value, res) {
				if hardNode.Content[i+1].Value != qty.String() {
					return false
				}
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func reencodeWithLimits(content string, nodes []*yaml.Node, hardNode *yaml.Node, limits map[corev1.ResourceName]resource.Quantity) string {
	for res, qty := range limits {
		found := false
		for i := 0; i+1 < len(hardNode.Content); i += 2 {
			if matchesResourceKey(hardNode.Content[i].Value, res) {
				hardNode.Content[i+1].Value = qty.String()
				hardNode.Content[i+1].Style = yaml.DoubleQuotedStyle
				found = true
				// Don't break, in case multiple aliases exist (e.g. cpu and requests.cpu)
			}
		}
		if !found {
			hardNode.Content = append(hardNode.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: string(res)},
				&yaml.Node{Kind: yaml.ScalarNode, Value: qty.String(), Style: yaml.DoubleQuotedStyle})
		}
	}

	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	for _, node := range nodes {
		if err := encoder.Encode(node); err != nil {
			return content
		}
	}
	return buf.String()
}

func matchesResourceKey(key string, res corev1.ResourceName) bool {
	if key == string(res) {
		return true
	}
	// Handle short names
	switch res {
	case corev1.ResourceRequestsCPU:
		return key == "cpu" || key == "requests.cpu"
	case corev1.ResourceRequestsMemory:
		return key == "memory" || key == "requests.memory"
	case corev1.ResourceRequestsStorage:
		return key == "storage" || key == "requests.storage"
	}
	return false
}
