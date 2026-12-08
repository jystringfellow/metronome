package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

// CommentClaim is a held claim by one GitHub author for one instance.
type CommentClaim struct{ Instance, Author string }

type claimComment struct {
	ID   int64
	Body string
	User struct{ Login string }
}

func claimCommand(body string) (instance string, held, ok bool) {
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		words := strings.Fields(line)
		if len(words) != 3 || !strings.EqualFold(words[0], "/metronome") || !InstanceName.MatchString(words[2]) {
			return "", false, false
		}
		if !strings.EqualFold(words[1], "claim") && !strings.EqualFold(words[1], "unclaim") {
			return "", false, false
		}
		return words[2], strings.EqualFold(words[1], "claim"), true
	}
	return "", false, false
}

func parseCommentClaims(data []byte) ([]CommentClaim, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var all []claimComment
	for page := 0; ; page++ {
		var comments []claimComment
		err := decoder.Decode(&comments)
		if err == io.EOF && page > 0 {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("claim comments: %w", err)
		}
		if comments == nil {
			return nil, fmt.Errorf("claim comments: expected an array")
		}
		all = append(all, comments...)
	}
	// GitHub returns creation order; IDs also preserve order across paginated snapshots.
	slices.SortStableFunc(all, func(a, b claimComment) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	held := map[CommentClaim]string{}
	for _, comment := range all {
		instance, claim, ok := claimCommand(comment.Body)
		if !ok {
			continue
		}
		author := strings.TrimSpace(comment.User.Login)
		if author == "" {
			return nil, fmt.Errorf("claim comments: command has no author")
		}
		key := CommentClaim{Instance: instance, Author: strings.ToLower(author)}
		if claim {
			held[key] = author
		} else {
			delete(held, key)
		}
	}
	claims := make([]CommentClaim, 0, len(held))
	for key, author := range held {
		claims = append(claims, CommentClaim{Instance: key.Instance, Author: author})
	}
	slices.SortFunc(claims, func(a, b CommentClaim) int { return strings.Compare(a.Instance+"@"+a.Author, b.Instance+"@"+b.Author) })
	return claims, nil
}

func (g GH) CommentClaims(ctx context.Context, repo string, number int) ([]CommentClaim, error) {
	data, err := g.call(ctx, repo, "api", "--paginate", fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", repo, number))
	if err != nil {
		return nil, err
	}
	return parseCommentClaims(data)
}
