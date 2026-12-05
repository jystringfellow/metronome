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

type MergeChangedFilesSource interface {
	PRMergeChangedPaths(ctx context.Context, repo string, number int, headSHA string, changed int) ([]string, bool, error)
}

func (g GH) PRMergeChangedPaths(ctx context.Context, repo string, number int, headSHA string, changed int) ([]string, bool, error) {
	const pageSize, maxEntries, maxBytes = 100, 300, 64 << 10
	invalid := errors.New("could not read complete head-pinned PR files")
	if !ValidRepo(repo) || number < 1 || strings.TrimSpace(headSHA) == "" || changed < 0 {
		return nil, false, invalid
	}
	endpoint := fmt.Sprintf("repos/%s/pulls/%d", repo, number)
	observe := func() (string, error) {
		var pr struct {
			Number       int
			State        string
			Head         struct{ SHA string }
			Base         struct{ Ref string }
			ChangedFiles *int `json:"changed_files"`
		}
		body, err := g.call(ctx, repo, "api", "--method", "GET", endpoint)
		if err != nil {
			return "", err
		}
		if !utf8.Valid(body) || json.Unmarshal(body, &pr) != nil || pr.Number != number || pr.State != "open" ||
			pr.Head.SHA != headSHA || pr.ChangedFiles == nil || *pr.ChangedFiles != changed || pr.Base.Ref == "" {
			return "", invalid
		}
		return pr.Base.Ref, nil
	}
	base, err := observe()
	if err != nil {
		return nil, false, err
	}
	if changed > maxEntries {
		return nil, true, nil
	}
	paths, count, used := []string{}, 0, len(`[]`)
	seenFiles, seenPaths := map[string]bool{}, map[string]bool{}
	valid := func(path string) bool { return path != "" && !strings.ContainsRune(path, 0) }
	truncated := false
pages:
	for page := 1; page <= maxEntries/pageSize; page++ {
		body, err := g.call(ctx, repo, "api", "--method", "GET", fmt.Sprintf("%s/files?per_page=%d&page=%d", endpoint, pageSize, page))
		if err != nil {
			return nil, false, err
		}
		var files []struct {
			Filename, Status string
			Previous         string `json:"previous_filename"`
		}
		if !utf8.Valid(body) || json.Unmarshal(body, &files) != nil || files == nil || len(files) > pageSize || count+len(files) > changed {
			return nil, false, invalid
		}
		for _, file := range files {
			if !valid(file.Filename) || seenFiles[file.Filename] || (file.Status == "renamed" && !valid(file.Previous)) ||
				(file.Previous != "" && !valid(file.Previous)) {
				return nil, false, invalid
			}
			seenFiles[file.Filename] = true
			for _, path := range []string{file.Filename, file.Previous} {
				if path == "" || seenPaths[path] {
					continue
				}
				encoded, _ := json.Marshal(path)
				used += len(encoded)
				if len(paths) > 0 {
					used++
				}
				if used > maxBytes {
					truncated = true
					break pages
				}
				seenPaths[path] = true
				paths = append(paths, path)
			}
		}
		count += len(files)
		if count == changed || len(files) < pageSize {
			break
		}
	}
	if !truncated && count != changed {
		return nil, false, invalid
	}
	after, err := observe()
	if err != nil {
		return nil, false, err
	}
	if after != base {
		return nil, false, invalid
	}
	if truncated {
		return nil, true, nil
	}
	return paths, false, nil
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
		if len(files) < pageSize || len(paths) == changed {
			if len(paths) < changed {
				return nil, false, invalid
			}
			return paths, false, nil
		}
		if len(paths) == maxPaths || used == maxBytes {
			return paths, len(paths) < changed, nil
		}
	}
	return nil, false, invalid
}
