package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

type ChangedFilesSource interface {
	PRChangedFiles(context.Context, string, int, int) ([]string, bool, error)
}

func (g GH) PRChangedFiles(ctx context.Context, repo string, number, changed int) ([]string, bool, error) {
	const pageSize, maxPaths, maxBytes = 100, 300, 64 << 10
	invalid := errors.New("could not read complete PR files")
	if !ValidRepo(repo) || number < 1 || changed < 0 {
		return nil, false, invalid
	}
	paths, used := []string{}, len(`[]`)
	seen := make(map[string]bool, min(changed, maxPaths))
	for page := 1; page <= maxPaths/pageSize; page++ {
		endpoint := fmt.Sprintf("repos/%s/pulls/%d/files?per_page=%d&page=%d", repo, number, pageSize, page)
		body, err := g.call(ctx, repo, "api", "--method", "GET", endpoint)
		var files []struct{ Filename string }
		if err != nil || !utf8.Valid(body) || json.Unmarshal(body, &files) != nil || files == nil || len(files) > pageSize {
			return nil, false, invalid
		}
		for _, file := range files {
			if file.Filename == "" || strings.ContainsRune(file.Filename, 0) || seen[file.Filename] {
				return nil, false, invalid
			}
			seen[file.Filename] = true
		}
		for _, file := range files {
			encoded, _ := json.Marshal(file.Filename)
			size := len(encoded)
			if len(paths) > 0 {
				size++
			}
			if used+size > maxBytes {
				return paths, true, nil
			}
			paths = append(paths, file.Filename)
			used += size
		}
		if len(paths) == maxPaths || used == maxBytes {
			return paths, len(paths) < changed, nil
		}
		if len(files) < pageSize || len(paths) == changed {
			if len(paths) < changed {
				return nil, false, invalid
			}
			return paths, false, nil
		}
	}
	return nil, false, invalid
}
