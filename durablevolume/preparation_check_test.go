//go:build linux

// The exported plan check authenticates the same bytes its apply reads and has
// no effect on the staged bundle or the journal directories.
package durablevolume

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

// Every path under each root with the facts a rewrite would change: kind, mode,
// owner, size, inode, modification time, attribute values and, for a regular
// file, its digest. Opening for these reads leaves all of them as they were.
func preparationCheckSnapshot(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			var stat syscall.Stat_t
			if err := syscall.Lstat(path, &stat); err != nil {
				return err
			}
			record := fmt.Sprintf("type=%o mode=%o uid=%d gid=%d size=%d inode=%d mtime=%d.%d", stat.Mode&syscall.S_IFMT, stat.Mode&07777, stat.Uid, stat.Gid, stat.Size, stat.Ino, stat.Mtim.Sec, stat.Mtim.Nsec)
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			names, listErr := listInventoryAttributes(file)
			if listErr != nil {
				return errors.Join(listErr, file.Close())
			}
			for _, name := range names {
				value, readErr := readInventoryAttribute(file, name, 4096)
				if readErr != nil {
					return errors.Join(readErr, file.Close())
				}
				record += fmt.Sprintf(" %s=%x", name, value)
			}
			if entry.Type().IsRegular() {
				hash := sha256.New()
				if _, copyErr := io.Copy(hash, file); copyErr != nil {
					return errors.Join(copyErr, file.Close())
				}
				record += " sha256=" + hex.EncodeToString(hash.Sum(nil))
			}
			snapshot[path] = record
			return file.Close()
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return snapshot
}

// An accepted plan passes the check with the staged tree and journal
// directories intact; a plan that no longer matches them is refused and changes
// nothing either.
func TestCheckOwnerLocalPreparationEnrollsNothing(t *testing.T) {
	f := newPreparationFixture(t)
	f.request.Scope = "owner-local"
	f.writeRequest(t)
	plan, err := PlanOwnerLocalPreparationWithHost(t.Context(), f.reference, preparationTestAdapter(), f.volume.host)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	accepted := Reference{Path: filepath.Join(filepath.Dir(f.request.ControlPath), "owner-local-plan.json"), Sha256: testDigest(raw)}
	if err := os.WriteFile(accepted.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	roots := []string{f.request.RootPath, filepath.Dir(f.request.MarkerPath), f.request.StagingDirectory}
	before := preparationCheckSnapshot(t, roots...)
	if err := CheckOwnerLocalPreparation(t.Context(), accepted); err != nil {
		t.Fatal("an accepted owner-local plan was refused: ", err)
	}
	if after := preparationCheckSnapshot(t, roots...); !reflect.DeepEqual(before, after) {
		t.Fatalf("the plan check changed the tree:\nbefore %#v\nafter %#v", before, after)
	}
	plan.Sources[0].Identity.Inode++
	raw, err = json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	refused := Reference{Path: accepted.Path, Sha256: testDigest(raw)}
	if err := os.WriteFile(refused.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	before = preparationCheckSnapshot(t, roots...)
	if err := CheckOwnerLocalPreparation(t.Context(), refused); !errors.Is(err, ErrIdentity) {
		t.Fatal("a plan with a source it did not stage was accepted: ", err)
	}
	if after := preparationCheckSnapshot(t, roots...); !reflect.DeepEqual(before, after) {
		t.Fatalf("the refused check changed the tree:\nbefore %#v\nafter %#v", before, after)
	}
	// The check takes the scope its apply takes, so daemon bytes never pass it.
	daemon := newPreparationFixture(t)
	daemon.build(t)
	if err := CheckOwnerLocalPreparation(t.Context(), daemon.accepted); err == nil {
		t.Fatal("a daemon plan passed the owner-local check")
	}
}
