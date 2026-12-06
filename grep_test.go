package warp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/heedle-ai/warp"
)

// record commits a tree of files (path -> content, one directory deep at
// most) on parents.
func record(t testing.TB, s *warp.Store, files map[string]string, parents ...warp.ID) warp.ID {
	t.Helper()
	dirs := map[string][]warp.Entry{}
	for path, content := range files {
		dir, name, ok := strings.Cut(path, "/")
		if !ok {
			dir, name = "", path
		}
		dirs[dir] = append(dirs[dir], warp.Entry{Name: name, Kind: warp.KindBlob, ID: must(s.PutBlob(ctx, []byte(content)))})
	}
	root := dirs[""]
	for dir, entries := range dirs {
		if dir != "" {
			root = append(root, warp.Entry{Name: dir, Kind: warp.KindTree, ID: must(s.PutTree(ctx, entries))})
		}
	}
	return must(s.Commit(ctx, warp.CommitSpec{Tree: must(s.PutTree(ctx, root)), Parents: parents, Message: "record", Author: author}))
}

// imported makes n commits in one git process (git fast-import), each on
// the one before, commit i holding files(i) (path -> content), and gives
// them oldest first.
func imported(t testing.TB, s *warp.Store, n int, files func(i int) map[string]string) []warp.ID {
	t.Helper()
	var in bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&in, "commit refs/imported/test\nmark :%d\ncommitter t <t@x> %d +0000\ndata 1\nx\n", i+1, 1700000000+i)
		if i > 0 {
			fmt.Fprintf(&in, "from :%d\n", i)
		}
		in.WriteString("deleteall\n")
		for path, content := range files(i) {
			fmt.Fprintf(&in, "M 100644 inline %s\ndata %d\n%s\n", path, len(content), content)
		}
	}
	cmd := exec.Command("git", "--git-dir", s.Dir(), "fast-import", "--quiet")
	cmd.Stdin = &in
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git fast-import: %v\n%s", err, out)
	}
	out, err := exec.Command("git", "--git-dir", s.Dir(), "rev-list", "--reverse", "refs/imported/test").Output()
	if err != nil {
		t.Fatal(err)
	}
	var ids []warp.ID
	for _, id := range strings.Fields(string(out)) {
		ids = append(ids, warp.ID(id))
	}
	if len(ids) != n {
		t.Fatalf("imported %d commits, want %d", len(ids), n)
	}
	return ids
}

// TestInv_GrepFindsTheCommitsThatHoldAWord: Grep answers with exactly the
// commits that hold any of the words, in the order given, in SHA-1 and
// SHA-256 stores; a word is a fixed string matched whatever its ASCII
// case, anywhere in a line, in binary files too; a word or a path that
// looks like an option, a regular expression or a pathspec is only text;
// the store's own configuration doesn't change what a word means; and
// commits that aren't in the store, or aren't commits, are refused.
// (Roadmap 12.4: git finds.)
func TestInv_GrepFindsTheCommitsThatHoldAWord(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		s := newStoreFormat(t, format)
		tiles := record(t, s, map[string]string{"program.draft": `(echo "museums")`, "outputs/n0": "Weather in Porto.", "outputs/n1": "The best TILES\nin Lisbon."})
		binary := record(t, s, map[string]string{"program.draft": "x", "outputs/shot": "\x89PNG\x00\x00 tiles \xff\x00"}, tiles)
		odd := record(t, s, map[string]string{"program.draft": "-e dash --help .* [a-z]+ a|b ^$ \\ *.go :(glob)**", "*": "star", "outputs/n0": "unrelated"}, binary)
		none := record(t, s, map[string]string{"program.draft": "x", "outputs/n0": "nothing", "notes": "tiles, but not where a search looks"}, odd)
		all := []warp.ID{none, odd, binary, tiles}
		where := []string{"program.draft", "outputs"}
		for _, c := range []struct {
			words, paths []string
			want         []warp.ID
		}{
			{[]string{"tiles"}, where, []warp.ID{binary, tiles}},
			{[]string{"TiLeS"}, where, []warp.ID{binary, tiles}},
			{[]string{"tiles"}, nil, []warp.ID{none, binary, tiles}},
			{[]string{"tiles"}, []string{"outputs/n1"}, []warp.ID{tiles}},
			{[]string{"tiles"}, []string{"notes"}, []warp.ID{none}},
			{[]string{"zeppelin"}, where, nil},
			{[]string{"zeppelin", "porto", "unrelated"}, where, []warp.ID{odd, tiles}},
			{[]string{"st TILES"}, where, []warp.ID{tiles}},   // a fixed string, spaces and all
			{[]string{"tiles in"}, where, nil},                // never across lines
			{[]string{"-e"}, where, []warp.ID{odd}},           // not an option
			{[]string{"--help"}, where, []warp.ID{odd}},       //
			{[]string{"-f/etc/passwd"}, where, nil},           //
			{[]string{".*"}, where, []warp.ID{odd}},           // not a regular expression
			{[]string{"[a-z]+"}, where, []warp.ID{odd}},       //
			{[]string{"a|b"}, where, []warp.ID{odd}},          //
			{[]string{"^$"}, where, []warp.ID{odd}},           //
			{[]string{"\\"}, where, []warp.ID{odd}},           //
			{[]string{"t.les"}, where, nil},                   //
			{[]string{"*.go"}, where, []warp.ID{odd}},         // not a pathspec
			{[]string{":(glob)**"}, where, []warp.ID{odd}},    //
			{[]string{"star"}, []string{"*"}, []warp.ID{odd}}, // a path is a name, never a pattern
			{[]string{"tiles"}, []string{"*"}, nil},           //
			{[]string{"tiles"}, []string{"out*"}, nil},        //
			{[]string{"tiles"}, []string{":(glob)**"}, nil},   //
			{[]string{"tiles"}, []string{":!notes"}, nil},     //
			{[]string{"tiles"}, []string{"--", "-e"}, nil},    //
		} {
			check := func(when string) {
				t.Helper()
				held, searched, err := s.Grep(ctx, all, c.words, c.paths)
				if err != nil || searched != len(all) || !reflect.DeepEqual(held, c.want) {
					t.Errorf("%s%s: Grep(%q, %q) = %v, %d, %v; want %v", format, when, c.words, c.paths, held, searched, err, c.want)
				}
			}
			check("")
			// The store's own configuration can't make a word a pattern,
			// colour the answer or change how names are written.
			for _, kv := range []string{"grep.patternType=perl", "grep.extendedRegexp=true", "color.grep=always", "color.ui=always", "grep.fullName=true", "grep.lineNumber=true", "core.quotePath=true"} {
				k, v, _ := strings.Cut(kv, "=")
				gitOut(t, s, "config", k, v)
			}
			check(", configured")
			for _, k := range []string{"grep.patternType", "grep.extendedRegexp", "color.grep", "color.ui", "grep.fullName", "grep.lineNumber", "core.quotePath"} {
				gitOut(t, s, "config", "--unset", k)
			}
		}
		// The order is the order given, whatever it is.
		if held, _, err := s.Grep(ctx, []warp.ID{tiles, none, binary}, []string{"tiles"}, where); err != nil || !reflect.DeepEqual(held, []warp.ID{tiles, binary}) {
			t.Errorf("%s: order: %v %v", format, held, err)
		}
		// No commits: nothing to search, and nothing found.
		if held, searched, err := s.Grep(ctx, nil, []string{"tiles"}, where); err != nil || held != nil || searched != 0 {
			t.Errorf("%s: no commits: %v %d %v", format, held, searched, err)
		}
		// Only full IDs of commits in the store.
		tree, _ := must2(t, s.Parents, tiles)
		missing := warp.ID(strings.Repeat("0", len(tiles)-1) + "1")
		for _, bad := range []warp.ID{tree, missing} {
			if _, _, err := s.Grep(ctx, []warp.ID{tiles, bad}, []string{"tiles"}, where); !errors.Is(err, warp.ErrNotFound) {
				t.Errorf("%s: Grep of %s: %v, want ErrNotFound", format, bad, err)
			}
		}
		for _, bad := range []warp.ID{"", "HEAD", "refs/imported/test", tiles[:12], tiles + "^", tiles + ":program.draft", "--all", "-e"} {
			if _, _, err := s.Grep(ctx, []warp.ID{tiles, bad}, []string{"tiles"}, where); !errors.Is(err, warp.ErrInvalid) {
				t.Errorf("%s: Grep of %q: %v, want ErrInvalid", format, bad, err)
			}
		}
		if _, _, err := s.Grep(ctx, []warp.ID{tiles, none, tiles}, []string{"tiles"}, where); !errors.Is(err, warp.ErrInvalid) {
			t.Errorf("%s: a commit given twice: %v", format, err)
		}
		// Words are text; paths are names of tree entries.
		for _, bad := range [][]string{nil, {}, {""}, {"tiles", ""}, {"two\nlines"}, {"nul\x00"}, {"tab\t"}, {"cr\r"}, {"bad \xff utf8"}} {
			if _, _, err := s.Grep(ctx, all, bad, where); !errors.Is(err, warp.ErrInvalid) {
				t.Errorf("%s: words %q: %v, want ErrInvalid", format, bad, err)
			}
		}
		for _, bad := range []string{"", "/", "/outputs", "outputs/", "outputs//n0", "..", "../x", "outputs/../notes", ".", ".git", "a\x00b"} {
			if _, _, err := s.Grep(ctx, all, []string{"tiles"}, []string{bad}); !errors.Is(err, warp.ErrInvalid) {
				t.Errorf("%s: path %q: %v, want ErrInvalid", format, bad, err)
			}
		}
	}
}

// TestInv_GrepIsTwoGitProcesses: Grep runs git twice, once to check the
// IDs and once to search, however many commits it is given. (Roadmap
// 12.4: loom read each record with two git processes of its own.)
func TestInv_GrepIsTwoGitProcesses(t *testing.T) {
	s := newStore(t)
	commits := imported(t, s, 300, func(i int) map[string]string {
		return map[string]string{"outputs/n0": fmt.Sprintf("tram %d", i%3)}
	})
	for _, n := range []int{1, 300} {
		calls := countGit(t)
		held, searched, err := s.Grep(ctx, commits[:n], []string{"tram 0"}, []string{"outputs"})
		if runs := calls(); runs != 2 || err != nil || searched != n || len(held) != (n+2)/3 {
			t.Errorf("%d commits: %d git processes, %d held, searched %d, %v; want 2 processes", n, runs, len(held), searched, err)
		}
	}
}

// TestInv_GrepIsBounded: each bound of a Grep holds at the bound and
// stops it one past: the commits searched, the words and their length and
// the paths (refused past the bound); the commits answered, git's output
// read and the time git is given (the answer stops early, and searched
// says where: what it holds is still exact). A caller that gives up gets
// its own error, not a short answer. (Roadmap 12.4.)
func TestInv_GrepIsBounded(t *testing.T) {
	s := newStore(t)
	// Commit i says "tram" when i is odd; the last one holds more matching
	// files, under longer names, than a Grep reads of git's output.
	const fat = warp.MaxGrepCommits
	commits := imported(t, s, warp.MaxGrepCommits+1, func(i int) map[string]string {
		if i == fat {
			files := map[string]string{}
			for f := 0; f <= warp.MaxGrepOutput/250; f++ {
				files[fmt.Sprintf("outputs/%0250d", f)] = "tram"
			}
			return files
		}
		files := map[string]string{"outputs/n0": []string{"bus", "tram"}[i%2]}
		if i == 0 || i == warp.MaxGrepCommits-1 {
			files["outputs/n1"] = "the ends"
		}
		return files
	})
	where := []string{"outputs"}

	// Commits: MaxGrepCommits are searched; one more is refused.
	all := commits[:warp.MaxGrepCommits]
	held, searched, err := s.Grep(ctx, all, []string{"ENDS"}, where)
	if err != nil || searched != len(all) || !reflect.DeepEqual(held, []warp.ID{all[0], all[len(all)-1]}) {
		t.Errorf("%d commits: held %v, searched %d, %v; want the first and the last", len(all), held, searched, err)
	}
	if _, _, err := s.Grep(ctx, commits, []string{"zeppelin"}, where); !errors.Is(err, warp.ErrInvalid) {
		t.Errorf("%d commits: %v, want ErrInvalid", len(commits), err)
	}
	if held, searched, err := s.Grep(ctx, commits[:warp.MaxGrepCommits], []string{"zeppelin"}, where); err != nil || len(held) != 0 || searched != warp.MaxGrepCommits {
		t.Errorf("%d commits, none holding: %d held, searched %d, %v", warp.MaxGrepCommits, len(held), searched, err)
	}

	// Results: exactly MaxGrepResults holders is the whole answer; with one
	// more, the answer is the first MaxGrepResults and says where it stopped.
	exact := commits[:2*warp.MaxGrepResults] // the odd ones say "tram"
	held, searched, err = s.Grep(ctx, exact, []string{"tram"}, where)
	if err != nil || len(held) != warp.MaxGrepResults || searched != len(exact) {
		t.Errorf("%d holders: %d held, searched %d of %d, %v", warp.MaxGrepResults, len(held), searched, len(exact), err)
	}
	held, searched, err = s.Grep(ctx, commits[:2*warp.MaxGrepResults+2], []string{"tram"}, where)
	if err != nil || len(held) != warp.MaxGrepResults || searched != 2*warp.MaxGrepResults || held[len(held)-1] != commits[searched-1] {
		t.Errorf("%d holders: %d held, searched %d, %v", warp.MaxGrepResults+1, len(held), searched, err)
	}

	// Output: a record with more matching files than a Grep reads stops the
	// search there. It is found; what follows it isn't searched.
	hostile := []warp.ID{commits[1], commits[2], commits[fat], commits[3], commits[5]}
	held, searched, err = s.Grep(ctx, hostile, []string{"tram"}, where)
	if err != nil || searched != 3 || !reflect.DeepEqual(held, []warp.ID{commits[1], commits[fat]}) {
		t.Errorf("past %d bytes of output: held %v, searched %d, %v; want two held and searched 3", warp.MaxGrepOutput, len(held), searched, err)
	}
	// Under the bound the same record stops nothing.
	if held, searched, err := s.Grep(ctx, hostile, []string{"tram"}, []string{"outputs/n0", fmt.Sprintf("outputs/%0250d", 7)}); err != nil || searched != len(hostile) || len(held) != 4 {
		t.Errorf("one file of it: held %d, searched %d, %v", len(held), searched, err)
	}

	// Words, their length, and paths.
	words := make([]string, warp.MaxGrepWords+1)
	for i := range words {
		words[i] = fmt.Sprintf("zeppelin%d", i)
	}
	words[warp.MaxGrepWords-1] = "tram"
	long := strings.Repeat("é", warp.MaxGrepWord/2)
	paths := make([]string, warp.MaxGrepPaths+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("p%d", i)
	}
	paths[warp.MaxGrepPaths-1] = "outputs"
	few := commits[:4]
	if held, _, err := s.Grep(ctx, few, words[:warp.MaxGrepWords], where); err != nil || len(held) != 2 {
		t.Errorf("%d words: %d held, %v", warp.MaxGrepWords, len(held), err)
	}
	if _, _, err := s.Grep(ctx, few, words, where); !errors.Is(err, warp.ErrInvalid) {
		t.Errorf("%d words: %v, want ErrInvalid", len(words), err)
	}
	if held, _, err := s.Grep(ctx, few, []string{long, "tram"}, where); err != nil || len(held) != 2 {
		t.Errorf("a word of %d bytes: %d held, %v", len(long), len(held), err)
	}
	if _, _, err := s.Grep(ctx, few, []string{long + "x", "tram"}, where); !errors.Is(err, warp.ErrInvalid) {
		t.Errorf("a word of %d bytes: %v, want ErrInvalid", len(long)+1, err)
	}
	if held, _, err := s.Grep(ctx, few, []string{"tram"}, paths[:warp.MaxGrepPaths]); err != nil || len(held) != 2 {
		t.Errorf("%d paths: %d held, %v", warp.MaxGrepPaths, len(held), err)
	}
	if _, _, err := s.Grep(ctx, few, []string{"tram"}, paths); !errors.Is(err, warp.ErrInvalid) {
		t.Errorf("%d paths: %v, want ErrInvalid", len(paths), err)
	}

	// Time: when git's time is up it is stopped, and the answer is what
	// was found by then, never an error and never the whole of it.
	restore := warp.SetGrepTime(time.Nanosecond)
	start := time.Now()
	held, searched, err = s.Grep(ctx, commits[:warp.MaxGrepCommits], []string{"zeppelin"}, where)
	restore()
	if err != nil || len(held) != 0 || searched != 0 || time.Since(start) > 5*time.Second {
		t.Errorf("out of time: %d held, searched %d, %v, after %v", len(held), searched, err, time.Since(start))
	}
	// The caller's own deadline or cancellation is the caller's error.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.Grep(gone, few, []string{"tram"}, where); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// snapshot is every file of a store, with its size, mode and time of
// change, and every ref.
func snapshot(t *testing.T, s *warp.Store) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(s.Dir(), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size := info.Size()
		if d.IsDir() {
			size = 0
		}
		fmt.Fprintf(&b, "%s %d %v %d\n", path, size, info.Mode(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String() + gitOut(t, s, "for-each-ref")
}

// TestLaw_GrepOnlyReads: a Grep leaves the store exactly as it was,
// whether it finds, finds nothing, stops at a bound or is refused: no ref
// moves, no object is written and no file of the store is made, removed
// or touched. (Roadmap 12.4: searching changes nothing.)
func TestLaw_GrepOnlyReads(t *testing.T) {
	s := newStore(t)
	commits := imported(t, s, 2*warp.MaxGrepResults+2, func(i int) map[string]string {
		return map[string]string{"program.draft": "x", "outputs/n0": fmt.Sprintf("tram %d", i)}
	})
	if err := s.Advance(ctx, "refs/loom/runs", "", commits[len(commits)-1]); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, s)
	found := 0
	for _, words := range [][]string{{"tram"}, {"tram 7"}, {"zeppelin"}, {"-e", "--help"}, {""}} {
		for _, paths := range [][]string{nil, {"outputs"}, {"program.draft", "nowhere"}, {".."}} {
			held, _, _ := s.Grep(ctx, commits, words, paths)
			found += len(held)
		}
	}
	restore := warp.SetGrepTime(time.Nanosecond)
	s.Grep(ctx, commits, []string{"tram"}, nil)
	restore()
	s.Grep(ctx, append([]warp.ID{"HEAD"}, commits...), []string{"tram"}, nil)
	if found < 2*warp.MaxGrepResults {
		t.Fatalf("the searches found %d commits: the check would be vacuous", found)
	}
	if after := snapshot(t, s); after != before {
		t.Errorf("Grep changed the store:\n%s\n%s", before, after)
	}
}

// FuzzGrep: for any word, file content and file name, Grep either refuses
// the word or the name (ErrInvalid) or says the commit holds the word
// exactly when a line of the file does, as a fixed string, whatever its
// ASCII case; and it looks only in the file named, never in the one
// beside it, whatever the name. So nothing in a word or a path is ever an
// option, a regular expression or a pathspec to git.
func FuzzGrep(f *testing.F) {
	for _, seed := range []struct{ word, content, name string }{
		{"tiles", "The best TILES in Lisbon", "n0"},
		{"-e", "an -e in text", "n0"},
		{"--help", "no help", "n0"},
		{"-f/etc/passwd", "root", "n0"},
		{"--no-index", "x", "n0"},
		{".*", "anything", "n0"},
		{"[a-z]", "abc", "n0"},
		{"a|b", "a", "n0"},
		{"^a", "a", "n0"},
		{"a$", "a", "n0"},
		{"\\", "back\\slash", "n0"},
		{"(", "(echo)", "n0"},
		{"a\\|b", "a", "n0"},
		{"tiles", "tiles", "*"},
		{"tiles", "tiles", ":(glob)**"},
		{"tiles", "tiles", ":!n0"},
		{"tiles", "tiles", "--"},
		{"tiles", "tiles", "-e"},
		{"tiles", "tiles", ".."},
		{"tiles", "ti\nles", "n0"},
		{"tiles", "bin\x00ary TILES\xff", "n0"},
		{"élan", "ÉLAN élan", "n0"},
		{"é", "\xc3", "n0"},
		{"K", "K", "n0"},
		{"two\nlines", "two\nlines", "n0"},
		{"", "x", "n0"},
	} {
		f.Add(seed.word, seed.content, seed.name)
	}
	s, err := warp.Init(ctx, f.TempDir()+"/store.git")
	if err != nil {
		f.Fatal(err)
	}
	lower := func(b []byte) []byte { // ASCII only, as git in the C locale
		b = bytes.Clone(b)
		for i, c := range b {
			if 'A' <= c && c <= 'Z' {
				b[i] = c + 'a' - 'A'
			}
		}
		return b
	}
	f.Fuzz(func(t *testing.T, word, content, name string) {
		if name == "beside" || len(name) > 200 {
			return
		}
		validWord := word != "" && len(word) <= warp.MaxGrepWord && utf8.ValidString(word) && strings.IndexFunc(word, unicode.IsControl) < 0
		// Grep takes a "/"-separated path whose every part is a name. The
		// record's tree is flat, so a path with a "/" names nothing in it.
		validName, flat := true, !strings.Contains(name, "/")
		for _, part := range strings.Split(name, "/") {
			validName = validName && warp.ValidName(part) == nil
		}
		// The file beside always holds the word, so a name read as a
		// pattern or an option would find it.
		files := map[string]string{"beside": "x " + word + " x"}
		if validName && flat {
			files[name] = content
		} else {
			content = ""
		}
		commit := record(t, s, files)
		held, searched, err := s.Grep(ctx, []warp.ID{commit}, []string{word}, []string{name})
		if !validWord || !validName {
			if !errors.Is(err, warp.ErrInvalid) {
				t.Fatalf("Grep(%q in %q) = %v, %v; want ErrInvalid", word, name, held, err)
			}
			return
		}
		want := false
		for _, line := range bytes.Split(lower([]byte(content)), []byte("\n")) {
			want = want || bytes.Contains(line, lower([]byte(word)))
		}
		if err != nil || searched != 1 || (len(held) == 1) != want || want && held[0] != commit {
			t.Fatalf("Grep(%q in %q holding %q) = %v, %d, %v; want held %v", word, name, content, held, searched, err, want)
		}
	})
}

// ExampleStore_Grep finds which records say a word.
func ExampleStore_Grep() {
	dir, _ := os.MkdirTemp("", "warp-example")
	defer os.RemoveAll(dir)
	s, _ := warp.Init(ctx, dir+"/store.git")
	said := func(text string, parents ...warp.ID) warp.ID {
		blob, _ := s.PutBlob(ctx, []byte(text))
		tree, _ := s.PutTree(ctx, []warp.Entry{{Name: "said", Kind: warp.KindBlob, ID: blob}})
		c, _ := s.Commit(ctx, warp.CommitSpec{Tree: tree, Parents: parents, Message: "run", Author: warp.Signature{Name: "warp", Email: "warp@heedle.ai", When: time.Unix(1700000000, 0)}})
		return c
	}
	first := said("The best tiles in Lisbon.")
	second := said("Weather in Porto.", first)
	third := said("TILES, again.", second)

	held, searched, err := s.Grep(ctx, []warp.ID{third, second, first}, []string{"tiles", ".*"}, []string{"said"})
	fmt.Println(len(held), "of", searched, "hold it:", held[0] == third, held[1] == first, err)
	// Output:
	// 2 of 3 hold it: true true <nil>
}
