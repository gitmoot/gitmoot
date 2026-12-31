package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ReviewLifecycleLimit bounds one repository tick to one metadata query.
const ReviewLifecycleLimit = 100

// ReviewLifecycles reads only the pinned numbers, never repository contents,
// review text or a page of unrelated pull requests. A missing PR is unknown,
// not closed. A NOT_FOUND on one alias must not strand its siblings.
func (c *GhClient) ReviewLifecycles(ctx context.Context, repo Repository, numbers []int64) (map[int64]PullRequest, error) {
	if len(numbers) == 0 || len(numbers) > ReviewLifecycleLimit {
		return nil, errors.New("invalid review lifecycle batch size")
	}
	var query strings.Builder
	query.WriteString(`query($owner:String!,$name:String!){repository(owner:$owner,name:$name){nameWithOwner `)
	for _, n := range numbers {
		if n <= 0 || n > 1<<31-1 {
			return nil, errors.New("invalid pull request number")
		}
		fmt.Fprintf(&query, `p%d:pullRequest(number:%d){number state merged isDraft headRefName headRefOid headRepository{nameWithOwner}} `, n, n)
	}
	query.WriteString(`}}`)
	result, runErr := c.run(ctx, false, "api", "graphql", "-f", "query="+query.String(), "-f", "owner="+repo.Owner, "-f", "name="+repo.Name)
	if ctx.Err() != nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		return nil, errors.Join(ctx.Err(), runErr)
	}
	var wire struct {
		Data   struct{ Repository map[string]json.RawMessage }
		Errors []struct {
			Type string
			Path []string
		}
	}
	if err := json.Unmarshal([]byte(result.Stdout), &wire); err != nil {
		return nil, err
	}
	if runErr != nil && len(wire.Errors) == 0 {
		return nil, runErr
	}
	r := wire.Data.Repository
	var base string
	if json.Unmarshal(r["nameWithOwner"], &base) != nil || !strings.EqualFold(base, repo.FullName()) {
		return nil, errors.New("review repository not confirmed")
	}
	for _, e := range wire.Errors {
		if e.Type != "NOT_FOUND" || len(e.Path) < 2 || e.Path[0] != "repository" || !strings.HasPrefix(e.Path[1], "p") {
			return nil, errors.New("review metadata query failed")
		}
		delete(r, e.Path[1])
	}
	pulls := make(map[int64]PullRequest, len(numbers))
	for _, n := range numbers {
		var p struct {
			Number                         int64
			State, HeadRefName, HeadRefOid string
			Merged, IsDraft                *bool
			HeadRepository                 struct{ NameWithOwner string }
		}
		if json.Unmarshal(r[fmt.Sprintf("p%d", n)], &p) != nil || p.Number != n || p.Merged == nil || p.IsDraft == nil || *p.Merged != (p.State == "MERGED") || !strings.EqualFold(p.HeadRepository.NameWithOwner, base) {
			continue
		}
		pulls[n] = PullRequest{Number: n, State: strings.ToLower(p.State), Merged: *p.Merged, Draft: *p.IsDraft, HeadRef: p.HeadRefName, HeadSHA: p.HeadRefOid, HeadRepoFullName: p.HeadRepository.NameWithOwner, BaseRepoFullName: base}
	}
	return pulls, nil
}
