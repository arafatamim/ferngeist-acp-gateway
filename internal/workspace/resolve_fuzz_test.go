package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzResolveWithinRootStaysInRoot checks the path-safety contract against a
// root holding symlinks to outside, to its parent and to itself: a resolved
// path lies inside the root, and when it exists, so does its real target.
func FuzzResolveWithinRootStaysInRoot(f *testing.F) {
	for _, seed := range []string{"sub/a.txt", "../x", "out/a.txt", "up/x", "dot/../x", "in/../../x", "sub/../../x", "./sub", ".", "a\\..\\..\\x", "/etc/passwd"} {
		f.Add(seed)
	}
	base := f.TempDir()
	outside := filepath.Join(base, "outside")
	root := filepath.Join(base, "root")
	for _, dir := range []string{outside, filepath.Join(root, "sub")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			f.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(outside, "a.txt"), filepath.Join(outside, "x"), filepath.Join(root, "sub", "a.txt")} {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			f.Fatal(err)
		}
	}
	for link, target := range map[string]string{"out": outside, "up": "..", "dot": ".", "in": "sub"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			f.Fatal(err)
		}
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, rel string) {
		got, err := ResolveWithinRoot(root, rel)
		if err != nil {
			return
		}
		if !SubpathOf(got, root) {
			t.Fatalf("ResolveWithinRoot(%q) = %q, outside %q", rel, got, root)
		}
		if real, err := filepath.EvalSymlinks(got); err == nil && !SubpathOf(real, realRoot) {
			t.Fatalf("ResolveWithinRoot(%q) = %q, which resolves to %q outside the root", rel, got, real)
		}
	})
}
