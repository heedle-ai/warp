package warp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// The bounds of one Grep.
const (
	// MaxGrepCommits is how many commits one Grep searches. Their IDs are
	// git's arguments, so the bound also keeps the command line well inside
	// what Linux and macOS allow (under 350 KiB with SHA-256 IDs).
	MaxGrepCommits = 4096
	// MaxGrepWords is how many words one Grep looks for.
	MaxGrepWords = 128
	// MaxGrepWord is how long a word may be, in bytes.
	MaxGrepWord = 256
	// MaxGrepPaths is how many paths one Grep may be kept to.
	MaxGrepPaths = 16
	// MaxGrepResults is how many commits one Grep answers with.
	MaxGrepResults = 1024
	// MaxGrepOutput is how much of git's output one Grep reads, in bytes.
	MaxGrepOutput = 4 << 20
	// MaxGrepTime is how long one Grep lets git search.
	MaxGrepTime = 10 * time.Second
)

// grepTime is MaxGrepTime, except in a test of the limit.
var grepTime = MaxGrepTime

// Grep finds which of commits hold any of words, in the files at or under
// paths ("/"-separated, relative to each commit's tree; none means every
// file), with one git grep however many commits there are (git grep -l -i
// -F), after one git cat-file that checks each ID is a commit. A word
// matches anywhere in a line, as a fixed string: nothing in it is a
// pattern or an option to git, and neither is anything in a path. Case is
// ignored for the ASCII letters only (git runs in the C locale). Binary
// files are searched too.
//
// held is those commits, in the order they were given. searched says how
// far the answer goes: held is exactly the holders among
// commits[:searched]. It is len(commits) unless a bound stopped the search
// early: MaxGrepResults holders found with more to come, MaxGrepOutput
// bytes of git's output read, or MaxGrepTime gone by. Grep only reads:
// nothing is written to the store and no ref moves.
//
// Errors: ErrInvalid for more than MaxGrepCommits commits, a malformed or
// repeated ID, no words or more than MaxGrepWords, a word that is empty,
// over MaxGrepWord bytes or not UTF-8 text free of control characters,
// more than MaxGrepPaths paths, or a path with a part ValidName refuses;
// ErrNotFound if an ID isn't a commit in the store.
func (s *Store) Grep(ctx context.Context, commits []ID, words, paths []string) (held []ID, searched int, err error) {
	if len(commits) > MaxGrepCommits {
		return nil, 0, fmt.Errorf("%w: %d commits to search; at most %d", ErrInvalid, len(commits), MaxGrepCommits)
	}
	if len(words) == 0 || len(words) > MaxGrepWords {
		return nil, 0, fmt.Errorf("%w: %d words to find; 1 to %d", ErrInvalid, len(words), MaxGrepWords)
	}
	if len(paths) > MaxGrepPaths {
		return nil, 0, fmt.Errorf("%w: %d paths to search; at most %d", ErrInvalid, len(paths), MaxGrepPaths)
	}
	// Everything after "grep" that isn't a fixed option of warp's own
	// follows a flag that takes it as its value (-e), is a full object ID,
	// or comes after "--" with pathspec magic off (--literal-pathspecs).
	args := []string{"--literal-pathspecs", "-c", "grep.patternType=fixed", "-c", "grep.extendedRegexp=false",
		"grep", "-l", "-z", "-i", "-F", "--no-color", "--no-textconv", "--no-recurse-submodules"}
	for _, w := range words {
		if w == "" || len(w) > MaxGrepWord || !cleanText(w, "") {
			return nil, 0, fmt.Errorf("%w: word %q: 1 to %d bytes of text without control characters", ErrInvalid, w, MaxGrepWord)
		}
		args = append(args, "-e", w)
	}
	at := make(map[ID]int, len(commits)) // each commit's place in commits
	var in bytes.Buffer
	for i, c := range commits {
		if err := validID(c); err != nil {
			return nil, 0, err
		}
		if _, dup := at[c]; dup {
			return nil, 0, fmt.Errorf("%w: commit %s is given twice", ErrInvalid, c)
		}
		at[c] = i
		in.WriteString(string(c) + "\n")
		args = append(args, string(c))
	}
	args = append(args, "--")
	for _, p := range paths {
		for _, part := range strings.Split(p, "/") {
			if err := ValidName(part); err != nil {
				return nil, 0, fmt.Errorf("%w: path %q", err, p)
			}
		}
		args = append(args, p)
	}
	if len(commits) == 0 {
		return nil, 0, nil
	}
	// One process says whether every ID is a commit here: git grep would
	// take a tree as well, and name a missing object only in a message.
	kinds, err := s.git(ctx, in.Bytes(), "cat-file", "--batch-check")
	if err != nil {
		return nil, 0, err
	}
	lines := strings.Split(strings.TrimSuffix(string(kinds), "\n"), "\n")
	if len(lines) != len(commits) {
		return nil, 0, fmt.Errorf("warp: unexpected git cat-file --batch-check output: %d lines for %d IDs", len(lines), len(commits))
	}
	for i, c := range commits {
		// "<id> commit <size>", or "<id> missing".
		if f := strings.Fields(lines[i]); len(f) != 3 || f[0] != string(c) || f[1] != "commit" {
			return nil, 0, fmt.Errorf("%w: commit %s", ErrNotFound, c)
		}
	}

	limited, cancel := context.WithTimeout(ctx, grepTime)
	defer cancel()
	cmd := gitCommand(limited, s.dir, args)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		if limited.Err() != nil && ctx.Err() == nil {
			return nil, 0, nil // out of time before git began
		}
		return nil, 0, err
	}
	// git answers "<commit>:<path>" and a NUL for each file that holds a
	// word, the commits in the order they were given. Only whole answers
	// count, and reading stops at the first bound.
	limit := &io.LimitedReader{R: out, N: MaxGrepOutput + 1}
	r := bufio.NewReader(limit)
	last, stopped := -1, false
	for {
		rec, rerr := r.ReadBytes(0)
		if rerr != nil {
			// The end, the output bound, or git was stopped: a last
			// answer without its NUL doesn't count.
			stopped = limit.N == 0
			break
		}
		id, _, _ := bytes.Cut(rec, []byte(":"))
		i, ok := at[ID(id)]
		if !ok || i < last {
			cancel()
			cmd.Wait()
			return nil, 0, fmt.Errorf("warp: unexpected git grep output %q", rec)
		}
		if i == last {
			continue // another file of the same commit
		}
		if len(held) == MaxGrepResults {
			stopped = true
			break
		}
		held, last = append(held, commits[i]), i
	}
	if stopped {
		cancel()
	}
	werr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return nil, 0, err // the caller stopped it, not a bound
	}
	if stopped || limited.Err() != nil {
		return held, last + 1, nil
	}
	// git grep exits with 1 when nothing matched.
	var ee *exec.ExitError
	if werr != nil && !(errors.As(werr, &ee) && ee.ExitCode() == 1 && len(held) == 0) {
		return nil, 0, fmt.Errorf("git grep: %w: %s", werr, strings.TrimSpace(stderr.String()))
	}
	return held, len(commits), nil
}
