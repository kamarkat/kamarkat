package emulator

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func copyDir(src, dst string) error {
	return copyDirExcluding(src, dst, nil)
}

func copyDirExcluding(src, dst string, skipTop map[string]bool) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		top := stringsSplitFirst(rel)
		if skipTop != nil && skipTop[top] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.Type()&os.ModeSymlink != 0 {
			linkTarget, lErr := os.Readlink(path)
			if lErr != nil {
				return lErr
			}
			_ = os.RemoveAll(target)
			return os.Symlink(linkTarget, target)
		}
		if d.IsDir() {
			di, iErr := d.Info()
			perm := os.FileMode(0o755)
			if iErr == nil {
				perm = di.Mode().Perm()
			}
			return os.MkdirAll(target, perm)
		}
		return copyFilePreserveMode(path, target)
	})
}

func stringsSplitFirst(rel string) string {
	for i := 0; i < len(rel); i++ {
		if rel[i] == filepath.Separator {
			return rel[:i]
		}
	}
	return rel
}

func copyFilePreserveMode(src, dst string) error {
	si, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, si.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func writeJSONFileAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
