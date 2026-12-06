package config

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// ValidateBranchPattern reports whether pattern is a valid ignore_branches
// entry: non-empty and syntactically valid for MatchBranch.
func ValidateBranchPattern(pattern string) error {
	if strings.TrimSpace(pattern) == "" {
		return errors.New("ignore_branches holds an empty branch name")
	}
	if err := ValidateGlobPattern(pattern); err != nil {
		return fmt.Errorf("invalid ignore_branches pattern %q: %w", pattern, err)
	}
	return nil
}

// ValidateGlobPattern reports whether pattern is syntactically valid for
// MatchBranch.
func ValidateGlobPattern(pattern string) error {
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return err
		}
	}
	return nil
}

// MatchBranch reports whether branch matches pattern.
//
// Each `/`-separated segment is matched with path.Match (`*`, `?`, `[...]`),
// except a full `**` segment:
//   - a leading or interior `**` (`**/working`, `a/**/b`) matches zero or more segments;
//   - a trailing `/**` (`wip/**`) matches one or more segments beneath the prefix;
//   - a bare `**` matches any non-empty branch.
func MatchBranch(pattern, branch string) bool {
	if pattern == "" || branch == "" {
		return false
	}
	if !strings.Contains(pattern, "**") {
		ok, err := path.Match(pattern, branch)
		return err == nil && ok
	}
	pats := strings.Split(pattern, "/")
	segs := strings.Split(branch, "/")
	if len(pats) == 1 && pats[0] == "**" {
		return true
	}

	// Memoized segment DP: 0 = unseen, 1 = false, 2 = true.
	cols := len(segs) + 1
	memo := make([]uint8, (len(pats)+1)*cols)
	var match func(i, j int) bool
	match = func(i, j int) bool {
		if i == len(pats) {
			return j == len(segs)
		}
		idx := i*cols + j
		if memo[idx] != 0 {
			return memo[idx] == 2
		}
		var ok bool
		if pats[i] == "**" {
			if i == len(pats)-1 && i > 0 {
				// Trailing `/**` requires at least one remaining segment.
				ok = j < len(segs)
			} else {
				ok = match(i+1, j) || (j < len(segs) && match(i, j+1))
			}
		} else if j < len(segs) {
			if m, err := path.Match(pats[i], segs[j]); err == nil && m {
				ok = match(i+1, j+1)
			}
		}
		if ok {
			memo[idx] = 2
		} else {
			memo[idx] = 1
		}
		return ok
	}
	return match(0, 0)
}

// BranchIgnored reports whether branch matches any pattern in patterns.
func BranchIgnored(branch string, patterns []string) bool {
	if branch == "" {
		return false
	}
	for _, p := range patterns {
		if MatchBranch(p, branch) {
			return true
		}
	}
	return false
}
