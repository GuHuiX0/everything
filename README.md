# qfind

Finds files by a few characters of their name, in a few milliseconds, on a Windows laptop **without administrator
rights**. It is a single program written in pure Go. It installs nothing, changes nothing outside its own folder and
opens no connection except on `127.0.0.1`.

Tools like Everything read the file table of the disk directly, which takes administrator rights. qfind lists the
folders that you can read anyway, remembers what it has seen in a small database, and follows the changes from then on.

## Build

Go 1.25 or later is enough. There is no C compiler involved.

```powershell
# on Windows
go build -trimpath -ldflags "-s -w -X main.version=1.0.0" -o qfind.exe ./cmd/qfind
```

```sh
# on any other system; GOARCH=arm64 works, too
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=1.0.0" -o qfind.exe ./cmd/qfind
```

The `asInvoker` manifest ([app.manifest](cmd/qfind/app.manifest)) is added to the program without further steps. After
changing it, run `go generate ./cmd/qfind`.

**Dependencies.** The program uses the three approved modules: `github.com/fsnotify/fsnotify v1.9.0`,
`modernc.org/sqlite v1.47.0` and `golang.org/x/sys v0.43.0`. SQLite needs seven more, **which Artifactory must provide as
well**:

```
github.com/dustin/go-humanize v1.0.1       modernc.org/libc v1.70.0
github.com/mattn/go-isatty v0.0.20         modernc.org/mathutil v1.7.1
github.com/ncruces/go-strftime v1.0.0      modernc.org/memory v1.11.0
github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec
```

These ten are enough to build and test on Windows; tests on Linux also use `github.com/google/uuid v1.6.0`. Do not update
`modernc.org/libc` on its own: SQLite works only with the version it was made for.

### Without Git, from a single text file

[gitingest.txt](restore/gitingest.txt) contains all files of this repository as text, in the format of
[gitingest](https://gitingest.com). This is how to get them back on a machine that has Go but cannot clone the
repository:

1. Download `gitingest.txt` and [restore.go](restore/restore.go) into the same folder. On GitHub, open each of them and
   choose *Download raw file*.
2. In that folder, run:

   ```powershell
   go run restore.go
   cd everything
   go build -trimpath -ldflags "-s -w" -o qfind.exe ./cmd/qfind
   ```

The script writes only into the new folder `everything`, and a checksum shows whether anything was changed on the way. The
modules listed above are not included; they come from Artifactory as usual.

`gitingest.txt` is as old as the commit that it names in its second line. To write it again, commit your changes and run
`go test ./restore -update`. Files from gitingest itself can be restored as well, but they lack the checksum, the icon and
the contents of binary files. The script says what to do about that.

## Use

```
qfind init C:\Users\me D:\Projects    choose what is indexed (optional, the default is your user folder)
qfind annual rep 2024                 search
qfind                                 search interactively
qfind serve                           keep the index up to date and offer a search page in the browser
qfind status                          show what is indexed
qfind -h                              everything else
```

The first search scans the disk, all later ones use the saved index. While `qfind serve` or an interactive session is
running, changes show up within a second or two, and every other `qfind` command asks that process. **Otherwise the index
stays as it is** until `qfind scan` compares it with the disk.

| Type | to find |
| --- | --- |
| `rep 24` | everything with both parts in its path, in any order; upper and lower case are the same |
| `"annual report"` | the words with a space in between |
| `*.docx`, `inv*2024` | what you would expect |
| `src\main` | files and folders called `main...` in a folder whose name ends with `src`, and everything below them |
| `anulrprt` | *Annual Report*, but only if nothing contains exactly what you typed (`-exact` turns this off) |

The best matches come first: the complete name, then its beginning, the beginning of a word in it, any other part of it,
and finally the path. Among equals, recently changed files win.

qfind does not start by itself. If your company allows it, a shortcut to `qfind.exe serve` in the Startup folder
(`shell:startup`) does that. To remove everything, delete the program and `%LOCALAPPDATA%\qfind`.

### Settings

`qfind init` writes `%LOCALAPPDATA%\qfind\config.json` with all settings:

| Setting | Default | |
| --- | --- | --- |
| `roots` | `%USERPROFILE%` | folders to index |
| `ignore` | `.git/`, `node_modules/`, `AppData/`, `*.tmp`, ... | `name/` ignores folders, `*.tmp` anything that matches, `C:\Build\Out` or `%TEMP%` one path |
| `watch` | `auto` | `recursive`, `fsnotify` or `off`, [see below](#following-changes-on-windows) |
| `max_watches` | 4096 | most folders the `fsnotify` watcher opens on Windows |
| `rescan_interval` | `1h` | complete comparison with the disk as a safety net, `0s` turns it off |
| `save_interval` | `30s` | how often changes are written to the database |
| `workers` | half the processors, 2 to 8 | folders read at the same time |
| `listen` | `127.0.0.1:0` | address of the search page; 0 picks a free port, `""` turns it off |

### Search from other programs

```powershell
$s = Get-Content $env:LOCALAPPDATA\qfind\server.json | ConvertFrom-Json
Invoke-RestMethod "http://$($s.addr)/api/search?q=report&limit=10" -Headers @{ Authorization = "Bearer $($s.token)" }
```

Parameters are `q`, `limit` (0 for all), `kind` (`files` or `dirs`) and `exact=1`. `/api/status` shows what
`qfind status` does.

## How it works

| Package | |
| --- | --- |
| [internal/scanner](internal/scanner) | reads folders with several workers; ignore rules; skips links, junctions and mount points, so there are no cycles |
| [internal/index](internal/index) | the index in memory: flat arrays without pointers, about 100 bytes per file |
| [internal/search](internal/search) | queries and ranking, two passes over those arrays |
| [internal/store](internal/store) | the snapshot in SQLite: loaded at the start, written in batches, never asked for a search |
| [internal/watcher](internal/watcher) | notifications from Windows, merged and debounced |
| [internal/engine](internal/engine) | keeps the index in step with the disk |
| [internal/server](internal/server), [cmd/qfind](cmd/qfind) | search page, JSON interface and command line |
| [tools/winres](tools/winres) | puts the manifest into the program |
| [restore](restore) | turns a [single text file](#without-git-from-a-single-text-file) back into this folder |

**Start.** The snapshot is loaded into memory and can be searched at once. Then every folder is compared with the disk in
the background. Folders that cannot be read keep what is known about them, and nothing is deleted while a drive is
missing.

**Search.** Each name has a 64-bit signature of the letter pairs in it. One `AND` rules out nearly every file without
looking at its name. It does the job of a trigram index at 8 bytes per file, with nothing to maintain.

**Changes.** A notification only says where to look; what counts is what is found there. Changes are collected until it
has been quiet for 250 ms, but no longer than 2 s. A folder with more than 32 changes is listed once instead. If Windows
reports that notifications were lost, that root is marked dirty and scanned again.

### Following changes on Windows

fsnotify is built in and works on all systems, but **on Windows the default is a different watcher**: a single recursive
`ReadDirectoryChangesW` for each root, through `golang.org/x/sys/windows`. To use fsnotify anyway, set
`"watch": "fsnotify"`. The reasons:

- fsnotify needs an open handle for every folder. According to
  [Microsoft](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-fsa/87f86c9b-6c2a-4803-84b7-131a74a434fa),
  a folder cannot be renamed while anything below it is open. So people could not rename their own folders while qfind is
  running. Someone who watched all subfolders with fsnotify was even
  [asked for administrator rights](https://github.com/fsnotify/fsnotify/issues/397) when removing the parent folder;
  watching the whole tree with one handle solved it.
- Each folder takes 16 KB for buffers, or 128 KB with the defaults of fsnotify. The recursive watcher needs 2 MB for each
  root, however large.
- fsnotify 1.9.0 has bugs in its Windows part. `Remove` can close a handle twice, and the second time it may belong to
  another file, such as the database. Renaming `foo` also changes the path that is reported for `foobar`. qfind works
  around them ([fsnotify_windows.go](internal/watcher/fsnotify_windows.go)), at the price of scanning the root again when
  a folder is renamed.

In this mode, folders beyond `max_watches` are only updated by the regular rescan.

## Rights and privacy

- The manifest says `asInvoker`. qfind never asks for more rights and uses no function that needs them. Folders you may
  not read are skipped and counted in `qfind status`.
- It writes nothing to the registry, starts no other programs and sends nothing anywhere. The settings accept only
  loopback addresses.
- Other users of the machine and web pages in your browser can reach `127.0.0.1`, too. So every request needs a random
  token that is new each time, and the expected host name.
- The database contains the names of your files, not their contents. It is in your own profile, like the token.

The program is not signed. If AppLocker or a similar product is in use, it probably has to be signed or approved first.

## Memory and garbage collection

Measured with real files (names of about 24 characters) on **Linux**, four cores at 2.3 GHz, without the watcher: the one
for Linux needs memory for every folder, the default one on Windows does not. So memory use should be about the same on
Windows. The time for scans will not: it depends on the disk and on the virus scanner.

| | 300,000 files in 25,000 folders | 1,000,000 files in 83,000 folders |
| --- | --- | --- |
| Index alone | 30 MB | 103 MB |
| Whole process, highest value at the start | 100 MB | 217 MB |
| Whole process, after that | 60 MB | 136 MB |
| Load the snapshot | 0.2 s | 0.6 s |
| Compare it with the disk | 0.9 s | 2.3 s |
| Very first scan | 1.1 s | 3.0 s |
| Search | 2 to 5 ms | 6 to 16 ms |
| `index.db` (contains full paths) | 73 MB | 255 MB |

The index has no pointers, so there is nothing in it for the garbage collector to follow: with a million files a
collection typically takes 0.7 ms and stops the program for 0.1 ms of that. What costs memory is the garbage that Go lets
pile up between two collections, by default as much as there is live data. That is why qfind collects more often
(`GOGC=25`) and returns memory to Windows after the first scan. The start with a million files, with other values:

| `GOGC` | 100 (Go's default) | 50 | **25** | 10 |
| --- | --- | --- | --- | --- |
| Highest value | 298 MB | 253 MB | **217 MB** | 197 MB |
| After that | 142 MB | 138 MB | **135 MB** | 134 MB |
| Processor time | 6.3 s | 6.5 s | **6.7 s** | 6.8 s |

- The environment variable `GOGC` overrides the 25. 10 is fine if memory is short.
- `GOMEMLIMIT` is not needed. Do not set it below the size of the index that `qfind status` shows, or the garbage
  collector will run all the time.
- What helps most is to index less. Each file or folder takes about 100 bytes, so ignoring 100,000 files of build output
  saves 10 MB.

## State of testing

All tests pass on Linux, with the race detector and as an ordinary user, and as a Windows program under Wine 9. **It has
not been run on a real Windows machine yet.** Wine differs from Windows where it matters here: it reports wrong paths in
renamed folders, does not keep anyone from renaming a folder, has no real links and junctions, and denies no access. It
also misses more and more changes the longer its server runs, so stop that (`wineserver -k`) before each run of the tests.

Please start with these on Windows:

1. `go test ./...` in this folder. On Windows this includes the tests for renamed folders and junctions that Wine skips.
2. Rename folders with subfolders while `qfind serve` is running.
3. OneDrive folders, which should be indexed without anything being downloaded.
4. Network drives. Notifications are often incomplete there, and the regular rescan has to make up for it.
