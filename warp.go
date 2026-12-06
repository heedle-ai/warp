package warp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ID is a Git object name in full lowercase hexadecimal form: 40 digits for
// SHA-1 repositories, 64 for SHA-256. Abbreviations and revision
// expressions are rejected.
type ID string

// Kind is the type of object a tree entry points to.
type Kind string

const (
	KindBlob Kind = "blob"
	KindTree Kind = "tree"
)

// Entry is one named entry of a tree.
type Entry struct {
	Name string
	Kind Kind
	ID   ID
}

// Trailer is one "Key: Value" line in a commit message's trailer block,
// the format read and written by git interpret-trailers. Keys are letters,
// digits and hyphens, starting with a letter or digit. Values are non-empty,
// on one line, without leading or trailing whitespace. A trailer reads back
// exactly as written, in order, duplicates included.
type Trailer struct {
	Key, Value string
}

// Signature identifies who made a commit and when. Git stores whole
// seconds, so When is truncated to the second.
type Signature struct {
	Name, Email string
	When        time.Time
}

// CommitSpec is everything a commit is made of. The same spec always
// produces the same commit ID.
type CommitSpec struct {
	Tree    ID
	Parents []ID
	// Message must not end in a paragraph Git would read as trailers; put
	// those in Trailers.
	Message  string
	Trailers []Trailer
	// Author is used as both author and committer.
	Author Signature
}

var (
	// ErrConflict means a ref was not where the caller expected, or another
	// writer held its lock: re-read the ref and try again. Nothing changed.
	ErrConflict = errors.New("warp: ref changed concurrently")
	// ErrNotFound means the object or ref does not exist.
	ErrNotFound = errors.New("warp: not found")
	// ErrInvalid means an argument can never be accepted: a malformed ID,
	// ref, name or trailer, or a ref update that isn't a fast-forward.
	// Retrying won't help.
	ErrInvalid = errors.New("warp: invalid argument")
)

// Store is a bare Git repository driven through the git command line.
// Every operation is one or more git plumbing commands, so the store can
// be inspected, backed up and replicated with ordinary git.
type Store struct {
	dir string
}

// Init creates a bare repository at dir, or opens it if one is already
// there (git init is safe to repeat).
func Init(ctx context.Context, dir string) (*Store, error) {
	if _, err := gitCmd(ctx, "", nil, []string{"init", "--bare", "--quiet", dir}); err != nil {
		return nil, err
	}
	return Open(ctx, dir)
}

// Open opens an existing bare repository.
func Open(ctx context.Context, dir string) (*Store, error) {
	s := &Store{dir: dir}
	out, err := s.git(ctx, nil, "rev-parse", "--is-bare-repository")
	if err != nil {
		return nil, fmt.Errorf("warp: open %s: %w", dir, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return nil, fmt.Errorf("warp: open %s: not a bare repository", dir)
	}
	return s, nil
}

// Dir is the repository path, for use with git --git-dir.
func (s *Store) Dir() string { return s.dir }

// HashBlob returns the ID data would have as a blob, without writing it
// or needing a store (git hash-object --stdin).
func HashBlob(ctx context.Context, data []byte) (ID, error) {
	out, err := gitCmd(ctx, "", data, []string{"hash-object", "--stdin"})
	if err != nil {
		return "", err
	}
	return ID(strings.TrimSpace(string(out))), nil
}

// PutBlob stores data and returns its ID (git hash-object -w).
func (s *Store) PutBlob(ctx context.Context, data []byte) (ID, error) {
	return s.id(s.git(ctx, data, "hash-object", "-w", "--stdin"))
}

// Blob returns the contents of a blob (git cat-file blob).
func (s *Store) Blob(ctx context.Context, id ID) ([]byte, error) {
	if err := s.exists(ctx, id, KindBlob); err != nil {
		return nil, err
	}
	return s.git(ctx, nil, "cat-file", "blob", string(id))
}

// Blobs returns the contents of many blobs, in the order of ids, from one
// git process (git cat-file --batch). Reading N blobs with Blob costs 2N.
// Like Blob, it returns ErrNotFound if any ID isn't a blob in the store.
func (s *Store) Blobs(ctx context.Context, ids []ID) ([][]byte, error) {
	var in bytes.Buffer
	for _, id := range ids {
		if err := validID(id); err != nil {
			return nil, err
		}
		in.WriteString(string(id) + "\n")
	}
	if len(ids) == 0 {
		return [][]byte{}, nil
	}
	out, err := s.git(ctx, in.Bytes(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	res := make([][]byte, 0, len(ids))
	for _, id := range ids {
		// Each object is "<id> <type> <size>\n<contents>\n", or
		// "<id> missing\n".
		head, rest, ok := bytes.Cut(out, []byte("\n"))
		f := strings.Fields(string(head))
		if !ok || len(f) != 3 || f[0] != string(id) || f[1] != string(KindBlob) {
			return nil, fmt.Errorf("%w: %s %s", ErrNotFound, KindBlob, id)
		}
		n, err := strconv.Atoi(f[2])
		if err != nil || n < 0 || len(rest) < n+1 || rest[n] != '\n' {
			return nil, fmt.Errorf("warp: unexpected git cat-file --batch output for %s", id)
		}
		res = append(res, bytes.Clone(rest[:n]))
		out = rest[n+1:]
	}
	return res, nil
}

// ValidName reports whether name can be a tree entry: non-empty, not ".",
// "..", or ".git" in any case, and without "/" or NUL. It does no I/O, so
// it is safe to call from Temporal workflow code.
func ValidName(name string) error {
	if name == "" || name == "." || name == ".." || strings.EqualFold(name, ".git") || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%w: tree entry name %q", ErrInvalid, name)
	}
	return nil
}

// PutTree stores a tree and returns its ID (git mktree). Entries may be
// in any order; git sorts them. Names must pass ValidName and be unique.
func (s *Store) PutTree(ctx context.Context, entries []Entry) (ID, error) {
	seen := make(map[string]bool, len(entries))
	var in bytes.Buffer
	for _, e := range entries {
		if err := ValidName(e.Name); err != nil {
			return "", err
		}
		if seen[e.Name] {
			return "", fmt.Errorf("%w: duplicate tree entry %q", ErrInvalid, e.Name)
		}
		seen[e.Name] = true
		mode := map[Kind]string{KindBlob: "100644", KindTree: "040000"}[e.Kind]
		if mode == "" {
			return "", fmt.Errorf("%w: entry %q: unknown kind %q", ErrInvalid, e.Name, e.Kind)
		}
		if err := validID(e.ID); err != nil {
			return "", err
		}
		fmt.Fprintf(&in, "%s %s %s\t%s\x00", mode, e.Kind, e.ID, e.Name)
	}
	return s.id(s.git(ctx, in.Bytes(), "mktree", "-z"))
}

// Tree returns a tree's entries in Git's order (git ls-tree).
func (s *Store) Tree(ctx context.Context, id ID) ([]Entry, error) {
	if err := s.exists(ctx, id, KindTree); err != nil {
		return nil, err
	}
	out, err := s.git(ctx, nil, "ls-tree", "-z", string(id))
	if err != nil {
		return nil, err
	}
	var entries []Entry
	for _, rec := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, name, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("warp: unexpected ls-tree output %q", rec)
		}
		entries = append(entries, Entry{Name: name, Kind: Kind(f[1]), ID: ID(f[2])})
	}
	return entries, nil
}

var trailerKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

func validTrailer(t Trailer) error {
	if !trailerKey.MatchString(t.Key) || t.Value == "" || !cleanText(t.Value, "") ||
		strings.TrimSpace(t.Value) != t.Value {
		return fmt.Errorf("%w: trailer %q: %q", ErrInvalid, t.Key, t.Value)
	}
	return nil
}

// Commit stores a commit and returns its ID (git commit-tree). Trailers
// are appended with git interpret-trailers, keeping duplicates and order.
func (s *Store) Commit(ctx context.Context, c CommitSpec) (ID, error) {
	if c.Author.Name == "" || c.Author.Email == "" {
		return "", fmt.Errorf("%w: commit needs an author name and email", ErrInvalid)
	}
	if err := s.exists(ctx, c.Tree, KindTree); err != nil {
		return "", err
	}
	for _, p := range c.Parents {
		if err := s.exists(ctx, p, "commit"); err != nil {
			return "", err
		}
	}
	// git log re-encodes bytes that aren't UTF-8, so they wouldn't read
	// back as written.
	if !cleanText(c.Message, "\n\t") || !cleanText(c.Author.Name, "") || !cleanText(c.Author.Email, "") {
		return "", fmt.Errorf("%w: commit text must be valid UTF-8 without control characters", ErrInvalid)
	}
	if subject, _, _ := strings.Cut(c.Message, "\n"); strings.TrimSpace(subject) == "" {
		return "", fmt.Errorf("%w: a commit message needs a non-blank first line", ErrInvalid)
	}
	msg := c.Message
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	// git treats a "---" line as the end of the message for trailers, and
	// git log then can't see trailers placed before it: reject it.
	for _, line := range strings.Split(msg, "\n") {
		if strings.HasPrefix(line, "---") {
			return "", fmt.Errorf("%w: message has a line starting with ---", ErrInvalid)
		}
	}
	// A message whose last paragraph parses as trailers would blur into
	// the real trailers on read; ask git whether it does.
	if parsed, err := s.git(ctx, []byte(msg), "interpret-trailers", "--parse"); err != nil {
		return "", err
	} else if len(bytes.TrimSpace(parsed)) > 0 {
		return "", fmt.Errorf("%w: message ends in trailer-like lines; use CommitSpec.Trailers", ErrInvalid)
	}
	if len(c.Trailers) > 0 {
		args := []string{"interpret-trailers", "--if-exists", "add", "--if-missing", "add"}
		for _, t := range c.Trailers {
			if err := validTrailer(t); err != nil {
				return "", err
			}
			args = append(args, "--trailer", t.Key+": "+t.Value)
		}
		out, err := s.git(ctx, []byte(msg), args...)
		if err != nil {
			return "", err
		}
		msg = string(out)
	}
	args := []string{"-c", "commit.gpgSign=false", "commit-tree", string(c.Tree)}
	for _, p := range c.Parents {
		args = append(args, "-p", string(p))
	}
	date := "@" + strconv.FormatInt(c.Author.When.Unix(), 10) + " +0000"
	env := []string{
		"GIT_AUTHOR_NAME=" + c.Author.Name, "GIT_AUTHOR_EMAIL=" + c.Author.Email, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + c.Author.Name, "GIT_COMMITTER_EMAIL=" + c.Author.Email, "GIT_COMMITTER_DATE=" + date,
	}
	return s.id(gitCmd(ctx, s.dir, []byte(msg), args, env...))
}

// Resolve returns the commit a ref points to. The name must match exactly
// (git show-ref --verify): Git's usual guessing, such as trying refs/tags/
// in front of it, is not applied. ok is false if the ref does not exist.
func (s *Store) Resolve(ctx context.Context, ref string) (id ID, ok bool, err error) {
	if err := checkRef(ctx, ref); err != nil {
		return "", false, err
	}
	out, err := s.git(ctx, nil, "show-ref", "--verify", "--hash", ref)
	if err != nil {
		if strings.Contains(err.Error(), "not a valid ref") {
			return "", false, nil
		}
		return "", false, err
	}
	id = ID(strings.TrimSpace(string(out)))
	if err := s.exists(ctx, id, "commit"); err != nil {
		return "", false, fmt.Errorf("%w: ref %s points to a non-commit %s", ErrInvalid, ref, id)
	}
	return id, true, nil
}

// Advance moves ref from old to next atomically (git update-ref). An empty
// old means "create ref; it must not exist yet". next must be a commit, and
// when old is set, next must descend from it: refs only move forward.
//
// Errors: ErrConflict if the ref isn't at old or another writer holds its
// lock (re-read and retry); ErrInvalid if the update can never succeed
// (bad name, not a commit, not a fast-forward, a name clash with another
// ref). Nothing changes on error.
func (s *Store) Advance(ctx context.Context, ref string, old, next ID) error {
	if err := checkRef(ctx, ref); err != nil {
		return err
	}
	if err := s.exists(ctx, next, "commit"); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	expected := old
	if old == "" {
		z, err := s.zeroID(ctx)
		if err != nil {
			return err
		}
		expected = z
	} else {
		if err := s.exists(ctx, old, "commit"); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if ok, err := s.IsAncestor(ctx, old, next); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%w: %s is not a descendant of %s", ErrInvalid, next, old)
		}
	}
	_, err := s.git(ctx, nil, "update-ref", "-m", "warp: advance", ref, string(next), string(expected))
	if err == nil {
		return nil
	}
	// Classify by looking at the ref, not by parsing the message.
	cur, exists, rerr := s.Resolve(ctx, ref)
	switch {
	case rerr != nil:
		return err
	case old == "" && exists, old != "" && cur != old:
		return fmt.Errorf("%w: %v", ErrConflict, err)
	case strings.Contains(err.Error(), ".lock': File exists"):
		return fmt.Errorf("%w: %v", ErrConflict, err)
	default:
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
}

// IsAncestor reports whether commit a is an ancestor of, or equal to,
// commit b (git merge-base --is-ancestor).
func (s *Store) IsAncestor(ctx context.Context, a, b ID) (bool, error) {
	if err := validID(a); err != nil {
		return false, err
	}
	if err := validID(b); err != nil {
		return false, err
	}
	_, err := s.git(ctx, nil, "merge-base", "--is-ancestor", string(a), string(b))
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// FindByTrailer returns the most recent commit reachable from commit from
// (including from itself) that has a trailer with exactly this key and
// value, compared case-sensitively and byte for byte (git log).
func (s *Store) FindByTrailer(ctx context.Context, from ID, key, value string) (id ID, ok bool, err error) {
	if err := validTrailer(Trailer{Key: key, Value: value}); err != nil {
		return "", false, err
	}
	if err := s.exists(ctx, from, "commit"); err != nil {
		return "", false, err
	}
	// git filters candidates natively (fixed-string grep over the message);
	// each candidate's trailers are then compared exactly.
	want := key + ": " + value
	out, err := s.git(ctx, nil, "log", "-F", "--grep", want,
		"--format=%H%x00%(trailers:only,unfold,separator=%x00)%x01", string(from))
	if err != nil {
		return "", false, err
	}
	for _, rec := range strings.Split(string(out), "\x01") {
		f := strings.Split(strings.TrimLeft(rec, "\n"), "\x00")
		for _, t := range f[1:] {
			if t == want {
				return ID(f[0]), true, nil
			}
		}
	}
	return "", false, nil
}

// CommitInfo describes one commit, as listed by Log.
type CommitInfo struct {
	ID       ID
	Tree     ID
	Parents  []ID
	Subject  string
	Time     time.Time
	Trailers []Trailer
}

// Log lists up to limit commits reachable from commit from, newest first,
// following first parents (git log --first-parent). limit <= 0 means all.
func (s *Store) Log(ctx context.Context, from ID, limit int) ([]CommitInfo, error) {
	if err := s.exists(ctx, from, "commit"); err != nil {
		return nil, err
	}
	args := []string{"log", "--first-parent", "--format=%H%x00%T%x00%P%x00%ct%x00%s%x00%(trailers:only,unfold,separator=%x1f)%x01"}
	if limit > 0 {
		args = append(args, "-n", strconv.Itoa(limit))
	}
	out, err := s.git(ctx, nil, append(args, string(from))...)
	if err != nil {
		return nil, err
	}
	var commits []CommitInfo
	for _, rec := range strings.Split(string(out), "\x01") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.Split(rec, "\x00")
		if len(f) != 6 {
			return nil, fmt.Errorf("warp: unexpected git log output %q", rec)
		}
		secs, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("warp: bad commit time %q", f[3])
		}
		c := CommitInfo{ID: ID(f[0]), Tree: ID(f[1]), Subject: f[4], Time: time.Unix(secs, 0).UTC()}
		for _, p := range strings.Fields(f[2]) {
			c.Parents = append(c.Parents, ID(p))
		}
		for _, t := range strings.Split(f[5], "\x1f") {
			if k, v, ok := strings.Cut(t, ": "); ok {
				c.Trailers = append(c.Trailers, Trailer{Key: k, Value: v})
			}
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// Diff returns the unified diff between two commits' trees (git diff),
// for display. It is plain text, without colour.
func (s *Store) Diff(ctx context.Context, a, b ID) ([]byte, error) {
	if err := s.exists(ctx, a, "commit"); err != nil {
		return nil, err
	}
	if err := s.exists(ctx, b, "commit"); err != nil {
		return nil, err
	}
	return s.git(ctx, nil, "diff", "--no-color", "--no-ext-diff", string(a), string(b))
}

// File is one blob in a tree, at any depth.
type File struct {
	Path string // "/"-separated, relative to the tree
	ID   ID
	Size int64
}

// Files lists every blob in a tree, at any depth, with its size, in Git's
// order, with one git process however deep the tree is (git ls-tree -r
// -l). Entries that aren't blobs (submodule commits) are left out.
func (s *Store) Files(ctx context.Context, tree ID) ([]File, error) {
	if err := s.exists(ctx, tree, KindTree); err != nil {
		return nil, err
	}
	out, err := s.git(ctx, nil, "ls-tree", "-r", "-l", "-z", string(tree))
	if err != nil {
		return nil, err
	}
	var files []File
	for _, rec := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			return nil, fmt.Errorf("warp: unexpected ls-tree output %q", rec)
		}
		if f[1] != string(KindBlob) {
			continue
		}
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("warp: unexpected ls-tree size %q", f[3])
		}
		files = append(files, File{Path: path, ID: ID(f[2]), Size: size})
	}
	return files, nil
}

// BlobSize returns a blob's size in bytes (git cat-file -s), without
// reading it.
func (s *Store) BlobSize(ctx context.Context, id ID) (int64, error) {
	if err := s.exists(ctx, id, KindBlob); err != nil {
		return 0, err
	}
	out, err := s.git(ctx, nil, "cat-file", "-s", string(id))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

// DiffBlobs returns the unified diff between two blobs (git diff), for
// display: one file's change between two records. Binary content is
// reported as "Binary files differ", never printed.
func (s *Store) DiffBlobs(ctx context.Context, a, b ID) ([]byte, error) {
	if err := s.exists(ctx, a, KindBlob); err != nil {
		return nil, err
	}
	if err := s.exists(ctx, b, KindBlob); err != nil {
		return nil, err
	}
	return s.git(ctx, nil, "diff", "--no-color", "--no-ext-diff", "--no-textconv", string(a), string(b))
}

// DiffTrees returns the unified diff between two trees (git diff), for
// display: every file's change from a to b. An empty a means the empty
// tree, so every file of b shows as added. It writes nothing to the
// store, and binary content is reported, never printed. With Git 2.42 or
// newer, no .gitattributes in the store changes what it shows.
func (s *Store) DiffTrees(ctx context.Context, a, b ID) ([]byte, error) {
	if a == "" {
		// The empty tree's ID, computed without writing it (no -w).
		id, err := s.id(s.git(ctx, nil, "hash-object", "-t", "tree", "--stdin"))
		if err != nil {
			return nil, err
		}
		a = id
	} else if err := s.exists(ctx, a, KindTree); err != nil {
		return nil, err
	}
	if err := s.exists(ctx, b, KindTree); err != nil {
		return nil, err
	}
	args := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", string(a), string(b)}
	// A bare store reads attributes from its HEAD's tree, so a
	// .gitattributes there ("* -diff") could hide every file's change.
	// Git 2.42 and newer read them from the empty tree instead; older
	// ones still report each hidden file as "Binary files differ".
	if s.needGit(ctx, 2, 42) == nil {
		empty, err := s.id(s.git(ctx, nil, "hash-object", "-t", "tree", "--stdin"))
		if err != nil {
			return nil, err
		}
		args = append([]string{"-c", "attr.tree=" + string(empty)}, args...)
	}
	return s.git(ctx, nil, args...)
}

// Trailers returns a commit's trailers in order. It reads them exactly as
// FindByTrailer and Log do (git log's %(trailers)), so the three never
// disagree.
func (s *Store) Trailers(ctx context.Context, commit ID) ([]Trailer, error) {
	if err := s.exists(ctx, commit, "commit"); err != nil {
		return nil, err
	}
	out, err := s.git(ctx, nil, "log", "-1", "--format=%(trailers:only,unfold,separator=%x00)", string(commit))
	if err != nil {
		return nil, err
	}
	var ts []Trailer
	for _, t := range strings.Split(strings.TrimRight(string(out), "\n"), "\x00") {
		if k, v, ok := strings.Cut(t, ": "); ok {
			ts = append(ts, Trailer{Key: k, Value: v})
		}
	}
	return ts, nil
}

// Parents returns a commit's tree and parent IDs.
func (s *Store) Parents(ctx context.Context, commit ID) (tree ID, parents []ID, err error) {
	if err := s.exists(ctx, commit, "commit"); err != nil {
		return "", nil, err
	}
	out, err := s.git(ctx, nil, "log", "-1", "--format=%T %P", string(commit))
	if err != nil {
		return "", nil, err
	}
	f := strings.Fields(string(out))
	for _, p := range f[1:] {
		parents = append(parents, ID(p))
	}
	return ID(f[0]), parents, nil
}

// CheckRef reports whether ref is a valid full ref name for a store: it
// starts with refs/ and passes git check-ref-format.
func CheckRef(ctx context.Context, ref string) error { return checkRef(ctx, ref) }

// === helpers ===============================================================

// cleanText reports whether s is valid UTF-8 with no control characters
// other than those in allowed. Git re-encodes invalid UTF-8 on read, can't
// store NUL, and warp's own parsing of git log output separates fields
// with control characters, so none may appear in commit text.
func cleanText(s, allowed string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && !strings.ContainsRune(allowed, r) {
			return false
		}
	}
	return true
}

var hexID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func validID(id ID) error {
	if !hexID.MatchString(string(id)) {
		return fmt.Errorf("%w: object ID %q", ErrInvalid, id)
	}
	return nil
}

func checkRef(ctx context.Context, ref string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("%w: ref %q must start with refs/", ErrInvalid, ref)
	}
	if _, err := gitCmd(ctx, "", nil, []string{"check-ref-format", ref}); err != nil {
		return fmt.Errorf("%w: ref name %q", ErrInvalid, ref)
	}
	return nil
}

// exists checks id is a well-formed ID of an object of the given kind.
func (s *Store) exists(ctx context.Context, id ID, kind Kind) error {
	if err := validID(id); err != nil {
		return err
	}
	out, err := s.git(ctx, nil, "cat-file", "-t", string(id))
	if err != nil || strings.TrimSpace(string(out)) != string(kind) {
		return fmt.Errorf("%w: %s %s", ErrNotFound, kind, id)
	}
	return nil
}

func (s *Store) zeroID(ctx context.Context) (ID, error) {
	out, err := s.git(ctx, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return "", err
	}
	n := map[string]int{"sha1": 40, "sha256": 64}[strings.TrimSpace(string(out))]
	if n == 0 {
		return "", fmt.Errorf("warp: unknown object format %q", out)
	}
	return ID(strings.Repeat("0", n)), nil
}

func (s *Store) id(out []byte, err error) (ID, error) {
	if err != nil {
		return "", err
	}
	return ID(strings.TrimSpace(string(out))), nil
}

func (s *Store) git(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	return gitCmd(ctx, s.dir, stdin, args)
}

// gitCmd runs git with a clean environment: no inherited GIT_* variables
// (a caller inside a git hook would otherwise redirect us), no system or
// global config, no prompts, and a fixed locale so messages are stable.
func gitCmd(ctx context.Context, gitDir string, stdin []byte, args []string, extraEnv ...string) ([]byte, error) {
	cmd := gitCommand(ctx, gitDir, args, extraEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", strings.Join(cmd.Args[1:], " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// gitCommand is the git command gitCmd runs, not yet started.
func gitCommand(ctx context.Context, gitDir string, args []string, extraEnv ...string) *exec.Cmd {
	if gitDir != "" {
		args = append([]string{"--git-dir", gitDir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "LC_") && !strings.HasPrefix(kv, "LANG") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}
