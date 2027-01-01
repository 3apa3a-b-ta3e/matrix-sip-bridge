package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// The state files (rooms.json, logins.json) are written to a temporary file, synced and renamed, so
// a crash or a power cut leaves either the old or the new one. The version before is kept as
// <file>.bak, which is used if the file turns out to be damaged all the same.

const backupSuffix = ".bak"

// readStateFile reads a state file; one that doesn't exist is a zero T. If the file is damaged, the
// backup is read instead, and damaged says what was wrong. err: neither can be read.
func readStateFile[T any](path string) (v T, damaged, err error) {
	read := func(p string) (v T, err error) {
		data, err := os.ReadFile(p)
		if err != nil {
			return v, err
		}
		if err = json.Unmarshal(data, &v); err != nil {
			err = fmt.Errorf("%s: %w", p, err)
		}
		return v, err
	}
	v, err = read(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return v, nil, nil
	}
	old, berr := read(path + backupSuffix)
	if errors.Is(berr, os.ErrNotExist) {
		return old, nil, err
	} else if berr != nil {
		return old, nil, fmt.Errorf("%w (and the backup can't be read either: %w)", err, berr)
	}
	// Out of the way: the next save would make it the backup
	if rerr := os.Rename(path, path+".damaged"); rerr != nil {
		return old, nil, rerr
	}
	return old, err, nil
}

// writeStateFile replaces a state file. keepOld: the version until now becomes the backup; else the
// new one does (what was deleted from it must not stay on the disk).
func writeStateFile(path string, v any, keepOld bool) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := path + ".new"
	_ = os.Remove(tmp) // left by a crash, maybe with other permissions
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Hard links, so that there is a file at path at any moment. A file system without them has no
	// backups
	backup := func() {
		_ = os.Remove(path + backupSuffix)
		_ = os.Link(path, path+backupSuffix)
	}
	if keepOld {
		backup()
		_ = os.Chmod(path+backupSuffix, 0o600) // older versions of the bridge let everyone read rooms.json
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if !keepOld {
		backup()
	}
	if d, err := os.Open(dir); err == nil { // the rename itself; not every file system can
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
