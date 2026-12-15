package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/filelock"
)

var errWrongFile = errors.New("does not match its checksum")

// Keep large, identified files outside the staging tree. Startup removes
// abandoned staging files. A partial download must never look installable.
func resumeDir(path string) string {
	key := sha256.Sum256([]byte(filepath.Base(path)))
	return filepath.Join(appdir.Cache(), "update-resume", hex.EncodeToString(key[:12]))
}

func resumable(ctx context.Context, a Asset, dst string) error {
	sum, err := hex.DecodeString(a.SHA256)
	if err != nil || len(sum) != sha256.Size || a.Size < 1<<20 {
		return downloadFile(ctx, a, dst, false)
	}
	dir := resumeDir(dst)
	unlock, held := filelock.Lock(filepath.Join(dir, "lock"), 0)
	if !held {
		return downloadFile(ctx, a, dst, false)
	}
	defer unlock()
	part := filepath.Join(dir, "download.part")
	identity := filepath.Join(dir, "identity")
	// Signed digest and expected size identify the exact bytes across
	// version changes, redirects and expiring URLs. Store no URLs or secrets.
	key := fmt.Sprintf("%x %d", sum, a.Size)
	saved, _ := os.ReadFile(identity)
	info, statErr := os.Lstat(part)
	reuse := statErr == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= a.Size &&
		string(saved) == key && !info.ModTime().After(time.Now()) && time.Since(info.ModTime()) < 7*24*time.Hour
	if !reuse {
		if err := clearFile(part); err != nil {
			return downloadFile(ctx, a, dst, false)
		}
		if err := clearFile(identity); err != nil {
			return downloadFile(ctx, a, dst, false)
		}
		if err := os.WriteFile(identity, []byte(key), 0600); err != nil {
			return downloadFile(ctx, a, dst, false)
		}
	}
	discard := func() { os.Remove(part); os.Remove(identity) }
	err = downloadFile(ctx, a, part, true)
	if reuse && errors.Is(err, errWrongFile) && ctx.Err() == nil {
		// A torn or edited prefix can only be detected after the suffix
		// arrives. Allow a single clean attempt, still checked in full.
		if e := clearFile(part); e != nil {
			return e
		}
		err = downloadFile(ctx, a, part, true)
	}
	if err != nil {
		c, _ := ctx.Value(transferKey{}).(*Transfer)
		if c != nil && c.Canceled() || (!Network(err) && ctx.Err() == nil) {
			discard()
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fi, statErr := os.Lstat(part); statErr != nil || !fi.Mode().IsRegular() || fi.Size() != a.Size {
		discard()
		return fmt.Errorf("%s has an unexpected size", filepath.Base(dst))
	}
	if err := os.Rename(part, dst); err == nil {
		os.Remove(identity)
		return nil
	}
	// The portable executable and the cache can be on different volumes.
	// Recheck the destination before exposing it to the installer.
	if err := copyVerified(part, dst, a); err != nil {
		return err
	}
	discard()
	return nil
}

func copyVerified(part, dst string, a Asset) error {
	src, err := os.Open(part)
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, src)
	if err == nil {
		err = out.Sync()
	}
	if e := out.Close(); err == nil {
		err = e
	}
	if err == nil && (n != a.Size || !strings.EqualFold(fileHash(dst), a.SHA256)) {
		err = errWrongFile
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}
