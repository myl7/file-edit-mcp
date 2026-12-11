// write tool handler (ARCHITECTURE §5.2): create-or-rewrite with no read
// requirement, and the atomic temp-file + rename write path shared with
// edit/multi_edit.

package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myl7/file-edit-mcp/internal/contentwarn"
	"github.com/myl7/file-edit-mcp/internal/errmsg"
)

// tempPrefix is the §5.2 same-directory temp-file prefix. The temp file
// lives in the target's directory so the rename onto the target is atomic
// (same filesystem, one inode swap).
const tempPrefix = ".file-edit-mcp-"

// tempAttempts bounds random-name generation: collisions are theoretically
// possible (O_EXCL loop), practically never hit twice.
const tempAttempts = 8

// writeAck is the (informal) structured output of write: §5 still specifies
// no output shape (BytesWritten stays informal), except the §5.7 warning
// field below, so Out stays `any`.
type writeAck struct {
	BytesWritten int64 `json:"bytes_written"`
	// Warning is the §5.7 content warning: non-empty when content contained
	// suspicious control characters. The write itself is never affected.
	Warning string `json:"warning,omitempty"`
}

// Write implements the write tool (§5.2): create-or-rewrite, never append.
// No prior read is required for an existing target: write replaces the
// whole file, so its result does not depend on what was there before. An
// existing target keeps its mode; a new one gets 0644. The content lands via
// the atomic temp+rename path, so a reader never sees a half-written file.
// The whole operation runs under the per-path locks (§7).
func (s *Conn) Write(ctx context.Context, _ *mcp.CallToolRequest, in WriteInput) (*mcp.CallToolResult, any, error) {
	resolved, err := s.Guard.Validate(in.FilePath)
	if err != nil {
		return nil, nil, err
	}

	// §7 order: process-level path lock, then the per-path session lock
	// (the §5.9 addition; see read.go for the rationale).
	release, err := s.Shared.plocks.LockContext(ctx, resolved)
	if err != nil {
		return nil, nil, errmsg.ETimeout("write")
	}
	defer release()
	unlock := s.Sess.LockFile(resolved)
	defer unlock()

	// Does the target exist, and with which mode? A directory is rejected.
	var (
		exists bool
		mode   = os.FileMode(0o644) // §5.2: new files get 0644
	)
	err = s.Retry.Do(func() error {
		return s.Roots.WithRoot(resolved, func(root *os.Root, rel string) error {
			info, err := root.Stat(rel)
			if err == nil {
				if info.IsDir() {
					return errmsg.EIsDir(resolved)
				}
				exists, mode = true, info.Mode().Perm()
				return nil
			}
			if errors.Is(err, fs.ErrNotExist) {
				// A missing parent was already rejected by pathguard (§3 step 8
				// → EParentMissing); reaching here means only the file is new.
				exists = false
				return nil
			}
			return err
		})
	})
	if err != nil {
		return nil, nil, mapFSErr(err, resolved)
	}

	if err := s.atomicWrite(resolved, []byte(in.Content), mode); err != nil {
		if !exists && errors.Is(err, fs.ErrNotExist) {
			// The parent vanished between validation and now.
			return nil, nil, errmsg.EParentMissing(filepath.Dir(resolved))
		}
		return nil, nil, mapFSErr(err, resolved)
	}

	// §5.7: on the success path only (errors keep their §6 catalog surface),
	// scan the received content for suspicious control characters and ride
	// the warning on the ack; the write above is untouched either way.
	warning := contentwarn.Render("content", contentwarn.Check(in.Content))
	if warning != "" {
		s.log().Warn("suspicious content in write", "path", resolved, "warning", warning)
	}
	return nil, any(writeAck{BytesWritten: int64(len(in.Content)), Warning: warning}), nil
}

// statFile stats resolved through the Root/retry pipeline.
func (s *Conn) statFile(resolved string) (size int64, mtime time.Time, mode os.FileMode, err error) {
	st, err := runFS(s, resolved, func() (os.FileInfo, error) {
		var info os.FileInfo
		err := s.Roots.WithRoot(resolved, func(root *os.Root, rel string) error {
			i, err := root.Stat(rel)
			if err != nil {
				return err
			}
			info = i
			return nil
		})
		return info, err
	})
	if err != nil {
		return 0, time.Time{}, 0, err
	}
	return st.Size(), st.ModTime(), st.Mode().Perm(), nil
}

// atomicWrite implements the §5.2 write path: a same-directory temp file
// (prefix .file-edit-mcp-), full content written, chmod to the final mode
// (the caller decides: original mode for existing targets, 0644 for new),
// then rename over the target. Any failure removes the temp file; the
// target either keeps its old content or (for new files) never appears.
//
// os.Root has no CreateTemp in Go 1.27, so the temp file is created with
// OpenFile(O_WRONLY|O_CREATE|O_EXCL) plus a random name — the O_EXCL loop
// stays inside the Root's openat confinement and leaves no TOCTOU window;
// no os.CreateTemp/os.Rename fallback is needed.
func (s *Conn) atomicWrite(resolved string, data []byte, mode os.FileMode) error {
	return s.Retry.Do(func() error {
		return s.Roots.WithRoot(resolved, func(root *os.Root, rel string) error {
			tmpRel, f, err := createTempIn(root, filepath.Dir(rel))
			if err != nil {
				return err
			}
			keep := false
			defer func() {
				if !keep {
					// §5.2: failure cleans the temp file; the target is
					// untouched because the rename never ran. Best effort.
					_ = root.Remove(tmpRel)
				}
			}()

			if _, err := f.Write(data); err != nil {
				_ = f.Close()
				return err
			}
			// fsync is best effort: on CIFS it is unreliable, and §5.2 defines
			// atomicity by the rename, not by durability.
			_ = f.Sync()
			if err := f.Close(); err != nil {
				return err
			}
			if err := root.Chmod(tmpRel, mode); err != nil {
				// §5.2: mode on CIFS is decorative — best effort, never fatal.
				s.log().Debug("chmod on temp file failed", "path", resolved, "err", err)
			}
			if err := s.rename(root, tmpRel, rel); err != nil {
				return err
			}
			keep = true
			return nil
		})
	})
}

// createTempIn creates an exclusive temp file inside dirRel (Root-relative,
// "." for the Root itself) and returns its Root-relative name plus the open
// handle. The O_EXCL loop retries random name collisions.
func createTempIn(root *os.Root, dirRel string) (string, *os.File, error) {
	prefix := tempPrefix
	if dirRel != "." && dirRel != string(filepath.Separator) {
		prefix = dirRel + "/" + tempPrefix
	}
	var lastErr error
	for i := 0; i < tempAttempts; i++ {
		name := prefix + randomSuffix()
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return name, f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", nil, err
		}
		lastErr = err
	}
	return "", nil, fmt.Errorf("no free temp name after %d attempts: %w", tempAttempts, lastErr)
}

// randomSuffix returns 8 random bytes hex-encoded (16 chars). crypto/rand
// never blocks after init on Linux/macOS; the fallback only covers
// pathological early-boot failures so the temp loop can still proceed.
func randomSuffix() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
