The complete list of guarantees, each with the test that guards it and the mistake it came from, is on [Invariants](Invariants). This page explains the ones that need more than a sentence.

[[/images/cas.svg|alt=Refs move forward by compare-and-swap]]

## Concurrency

Every `Advance` is a separate `git update-ref` process, so the concurrency test covers separate processes, not just goroutines.

## Single protocol for writers

warp writes only through Git's own commands, so it uses Git's own lock files. A person running `git` against the store at the same time as warp is coordinated with it, never silently overwritten. To keep history meaningful, still move warp's refs only through warp.

## Merging

`MergeTrees` is `git merge-tree`, so it behaves like Git's merge in every way:

- **Files merge line by line.** If ours changes the first line of a file and theirs the last, the result has both and no conflict: a file neither side wrote (`TestMergeTrees_MultiLineFilesMergeByLine`).
- **Subtrees merge path by path** inside them.
- **Renames are always followed.** If one side deletes a path and adds similar content under another name, the other side's change follows it there. `merge.renames=false` and `-X no-renames` don't turn this off in `git merge-tree` (`TestMergeTrees_RenamesAreFollowed`).
- **The store's config and attributes apply,** including merge drivers. warp creates stores without any; don't add them.

It's a whole-entry, per-path merge only for a flat tree of one-line blobs where no side deletes a path. [loom](https://github.com/heedle-ai/loom/wiki/Branching-and-Merging)'s beliefs index is exactly that, and loom refuses any index that isn't.

## Searching

`Grep` says which of the commits it is given hold any of some words. It is `git grep` over each commit's tree, and it only reads: no ref moves, no object is written and no file of the store is touched (`TestLaw_GrepOnlyReads`).

```go
held, searched, err := s.Grep(ctx, []warp.ID{third, second, first}, []string{"tiles", ".*"}, []string{"said"})
fmt.Println(len(held), "of", searched, "hold it:", held[0] == third, held[1] == first, err)
```

```text
2 of 3 hold it: true true <nil>
```

This is `ExampleStore_Grep` in `grep_test.go`, so `go test` checks it: the first commit says "The best tiles in Lisbon.", the third "TILES, again.", and `.*` finds nothing, because it is a word like any other.

**Why `git grep`, not `git log`'s search.** A record is a commit whose tree holds everything the run made, so the question is which trees *hold* a word. `git log -S` and `-G` answer a different one: in which commits the number of times a string occurs *changed* from the parent's. A run that says what the run before it said changes nothing, so they would miss it; and `git log --grep` reads only commit messages. `git grep` takes many commits in one process and reads each one's tree as it is.

**Words and paths are data.** Each word reaches git as the value of its own `-e`, with `-F` (a fixed string), so `-e`, `--help`, `.*` and `[a-z]` are only text to find. Paths come after `--` with `--literal-pathspecs`, so `*`, `:(glob)**` and `:!x` are only names; each part of a path must be a name `ValidName` accepts. Commits are full IDs, checked to be commits in the store. The store's own `grep.*` and `color.*` settings don't change any of this (`TestInv_GrepFindsTheCommitsThatHoldAWord`, `FuzzGrep`).

**Matching.** A word matches anywhere in a line, never across lines, in binary files too. Case is ignored for the ASCII letters only: warp runs git in the C locale, so `É` and `é` are different bytes. A caller that needs more folds the words itself.

**Bounds.** Each has a name, and `TestInv_GrepIsBounded` tests each at the bound and one past it.

| Bound | Value | Past it |
|---|---|---|
| `MaxGrepCommits` | 4096 commits searched | `ErrInvalid` |
| `MaxGrepWords` | 128 words | `ErrInvalid` |
| `MaxGrepWord` | 256 bytes a word | `ErrInvalid` |
| `MaxGrepPaths` | 16 paths | `ErrInvalid` |
| `MaxGrepResults` | 1024 commits answered | The answer stops early |
| `MaxGrepOutput` | 4 MiB of git's output read | git is stopped; the answer stops early |
| `MaxGrepTime` | 10 seconds for git | git is stopped; the answer stops early |

An answer that stops early says where: `searched` is how many of the commits, from the first, the answer covers, and `held` is exactly the holders among those. So a record with a hundred thousand matching files, or one that takes git a long time, costs the records after it their search, never the caller its memory or its time. The IDs are git's arguments (git grep reads revisions from nowhere else), which is why `MaxGrepCommits` exists: 4096 SHA-256 IDs are under 350 KiB, well inside what Linux and macOS allow a command line. `Grep` runs git twice whatever the number of commits (`TestInv_GrepIsTwoGitProcesses`). One thing it doesn't bound is git's memory: git reads each file it searches whole.

## What warp doesn't do

- **Merge contents for you.** `MergeTrees` exposes Git's three-way merge of trees, nothing more: it reports conflicts and leaves them for the caller to resolve. [loom](https://github.com/heedle-ai/loom/wiki/Branching-and-Merging) uses it on its beliefs index, where every path is a whole run, so no file is ever merged line by line into something no run produced.
- **Undo real-world actions.** Moving a ref back doesn't unsend an email.
- **Privacy.** Anything you `git push` is readable by whoever can read the remote. Push agent knowledge only to private remotes.
- **Network filesystems.** Git's locking assumes a local disk.
- **Stale lock files.** If a process dies while holding a ref's lock, `<ref>.lock` stays behind and every `Advance` on that ref returns `ErrConflict`. Git doesn't remove it automatically, and neither does warp: check no git process is running, then delete the `.lock` file under the store.
