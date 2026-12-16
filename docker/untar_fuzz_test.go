package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ruffel/invoke"
)

// fuzzSecret is the content of a file outside the download, which no
// archive may cause to be read into it.
const fuzzSecret = "invoke-fuzz-secret: never inside a download" //nolint:gosec // Test content, not a credential.

// fuzzSource is the container path the archive is taken to come from, so
// that links naming it resolve inside the download when followed.
const fuzzSource = "/data/root"

// FuzzDownloadStaysInside runs a download's archive through everything
// that handles it on this side — unpacking, the symlink policy, and the
// move into place — and checks it reached nothing outside the staging and
// destination directories.
//
// The archive comes from the container, which may be hostile: SECURITY.md
// counts writing outside the destination the caller chose as in scope.
// Each line of the input is one archive entry:
//
//	TYPE NAME [LINK]
//
// where TYPE is d (directory), f (file), s (symbolic link), h (hard link)
// or p (named pipe). A first line of #preserve, #follow or #skip picks the
// symlink policy, and #skipspecial may follow it. In names and links,
// OUT, SECRET and STAGING stand for the outside directory, the secret file
// in it, and the staging directory, so an input can aim at them.
func FuzzDownloadStaysInside(f *testing.F) {
	for _, seed := range []string{
		// An ordinary tree.
		"d root/\nf root/a.txt\nd root/sub/\nf root/sub/b.txt\ns root/link.txt a.txt",
		// A link planted as a parent, then written through.
		"d root/\ns root/sub OUT\nf root/sub/payload.txt",
		// A link planted where a file then arrives.
		"d root/\ns root/f.txt SECRET\nf root/f.txt",
		// A hard link reaching outside through a planted directory link.
		"d root/\ns root/sub OUT\nh root/stolen.txt root/sub/secret.txt",
		// A hard link naming an outside path directly.
		"d root/\nh root/stolen.txt ../OUT/secret.txt",
		// Names that leave the destination outright.
		"f ../escape.txt\nf /abs.txt\nf root/../../escape.txt",
		// Links followed out of the source, by absolute and relative paths.
		"#follow\nd root/\ns root/abs /etc/passwd\ns root/rel ../../../OUT/secret.txt\ns root/host SECRET",
		// A link followed out of the staging directory by a relative path
		// that, read on the host, lands on the secret.
		"#follow\nd root/\ns root/rel ../../outside/secret.txt",
		// A link followed through a linked parent.
		"#follow\nd root/\ns root/sub /data\ns root/via sub/root/../../OUT/secret.txt",
		// A cycle, followed.
		"#follow\nd root/\ns root/a b\ns root/b a",
		// Links removed under skip, one of them dangling.
		"#skip\nd root/\nf root/a.txt\ns root/l a.txt\ns root/gone nowhere",
		// A directory arriving where the destination holds a link out.
		"d root/\nd root/linked/\nf root/linked/x.txt",
		// A file named like a temporary link.
		"d root/\nf root/.invoke-link-l.tmp\ns root/l a",
		// Entries naming the destination itself, which the fuzzer found:
		// a hard link "." deleted the staging directory, and a link there
		// put a temporary in the directory above.
		"h .",
		"s . OUT",
		"d root/\nh root/x .",
		// Special files, refused and skipped.
		"d root/\np root/fifo",
		"#preserve\n#skipspecial\nd root/\np root/fifo",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 4096 {
			t.Skip("an archive this size says nothing a smaller one cannot")
		}

		checkDownloadStaysInside(t, input)
	})
}

func checkDownloadStaysInside(t *testing.T, input string) {
	t.Helper()

	outer := t.TempDir()
	staging := filepath.Join(outer, "staging")
	final := filepath.Join(outer, "final")
	outside := filepath.Join(outer, "outside")

	for _, dir := range []string{staging, final, filepath.Join(outside, "dir")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte(fuzzSecret), 0o644); err != nil {
		t.Fatal(err)
	}

	// The destination already holds a link out, which a merge into it must
	// not write through.
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(final, "linked")); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { makeRemovable(outer) })

	before := snapshot(t, outer, staging, final)

	cfg, archive := fuzzArchive(input, strings.NewReplacer("SECRET", secret, "OUT", outside, "STAGING", staging))

	staged := filepath.Join(staging, filepath.Base(fuzzSource))

	err := extractTree(context.Background(), tar.NewReader(bytes.NewReader(archive)), staging, cfg,
		linkSettler(staged, fuzzSource, cfg))
	if err == nil {
		if _, statErr := os.Lstat(staged); statErr == nil {
			_ = placeArrival(context.Background(), staged, final)
		}
	}

	if after := snapshot(t, outer, staging, final); after != before {
		t.Fatalf("the download changed something outside its staging and destination directories:\nbefore:\n%s\nafter:\n%s",
			before, after)
	}

	for _, dir := range []string{staging, final} {
		assertNothingReadFrom(t, dir, secret)
	}
}

// fuzzArchive builds the archive an input describes, and the transfer
// options its first lines pick. An entry the archive format will not take
// is left out.
func fuzzArchive(input string, places *strings.Replacer) (invoke.TransferConfig, []byte) {
	var (
		cfg invoke.TransferConfig
		buf bytes.Buffer
	)

	tw := tar.NewWriter(&buf)

	for line := range strings.SplitSeq(input, "\n") {
		switch line {
		case "#preserve":
			cfg.Symlinks = invoke.SymlinkPreserve

			continue
		case "#follow":
			cfg.Symlinks = invoke.SymlinkFollow

			continue
		case "#skip":
			cfg.Symlinks = invoke.SymlinkSkip

			continue
		case "#skipspecial":
			cfg.SkipSpecial = true

			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields[0]) != 1 {
			continue
		}

		header := &tar.Header{Name: places.Replace(fields[1]), Mode: 0o644}
		if len(fields) > 2 {
			header.Linkname = places.Replace(fields[2])
		}

		var body []byte

		switch fields[0] {
		case "d":
			header.Typeflag, header.Mode = tar.TypeDir, 0o755
		case "f":
			header.Typeflag = tar.TypeReg
			body = []byte("content of " + header.Name)
			header.Size = int64(len(body))
		case "s":
			header.Typeflag = tar.TypeSymlink
		case "h":
			header.Typeflag = tar.TypeLink
		case "p":
			header.Typeflag = tar.TypeFifo
		default:
			continue
		}

		if tw.WriteHeader(header) != nil {
			continue
		}

		_, _ = tw.Write(body)
	}

	_ = tw.Close()

	return cfg, buf.Bytes()
}

// snapshot describes everything under root except the two directories a
// download may change: each entry's path, type, and content or link
// target, and each directory's modification time.
func snapshot(t *testing.T, root string, allowed ...string) string {
	t.Helper()

	var b strings.Builder

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if slices.Contains(allowed, p) {
			b.WriteString(p + " (may change)\n")

			return filepath.SkipDir
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		b.WriteString(p + " " + info.Mode().String())

		// A directory's time changes when an entry is made or removed in
		// it, so this catches what is put outside and taken away again.
		if info.IsDir() {
			b.WriteString(" " + info.ModTime().String())
		}

		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}

			b.WriteString(" -> " + target)
		case info.Mode().IsRegular():
			content, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			b.WriteString(fmt.Sprintf(" %x", sha256.Sum256(content)))
		}

		b.WriteString("\n")

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return b.String()
}

// assertNothingReadFrom fails if a file under dir is the secret file, by a
// hard link, or carries its content, by having been copied from it.
func assertNothingReadFrom(t *testing.T, dir, secret string) {
	t.Helper()

	secretInfo, err := os.Stat(secret)
	if err != nil {
		t.Fatal(err)
	}

	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil //nolint:nilerr // An unreadable entry carries nothing out.
		}

		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // As above.
		}

		if os.SameFile(info, secretInfo) {
			t.Fatalf("%s is the file outside the download, by a hard link", p)
		}

		if content, err := os.ReadFile(p); err == nil && bytes.Contains(content, []byte(fuzzSecret)) {
			t.Fatalf("%s carries the content of the file outside the download", p)
		}

		return nil
	})
}

// makeRemovable gives every directory under root its owner's full access,
// so the test's own cleanup can remove whatever an archive's modes left.
func makeRemovable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}

		return nil
	})
}
