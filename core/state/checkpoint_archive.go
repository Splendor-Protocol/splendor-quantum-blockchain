package state

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// StageArchive retains a node-owned, resumable copy until block and state are
// both durable. Recovery can finish even if the operator unmounts the archive.
func (d *SnapshotDownload) StageArchive(dir string) (*SnapshotDownload, error) {
	if !d.readOnly || !d.Done() || dir == "" {
		return nil, errors.New("state: expected a complete archive and a staging directory")
	}
	src, err := filepath.EvalSymlinks(d.dir)
	if err != nil {
		return nil, err
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	dst, err := filepath.Abs(filepath.Join(parent, filepath.Base(dir)))
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(dst); err == nil && !info.IsDir() {
		return nil, errors.New("state: staging path must be a directory")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, paths := range [][2]string{{src, dst}, {dst, src}} {
		rel, err := filepath.Rel(paths[0], paths[1])
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return nil, errors.New("state: archive and staging paths overlap")
		}
	}
	stage, err := OpenSnapshotDownload(dst, d.maxBytes)
	if err != nil {
		return nil, err
	}
	if err := stage.AcceptHead(d.head, d.Height()); err != nil {
		return nil, err
	}
	if !stage.Done() {
		cursor := stage.AfterKey()
		var previous []byte
		page := make([]types.StateLeaf, 0, 1024)
		pageBytes := 0
		err = forEachLeafJSONL(d.leavesPath(), func(l types.StateLeaf) error {
			if len(l.Key) == 0 || bytes.Compare(l.Key, previous) <= 0 {
				return errors.New("state: archive keys must be strictly increasing")
			}
			previous = append(previous[:0], l.Key...)
			if bytes.Compare(l.Key, cursor) <= 0 {
				return nil
			}
			leafBytes := len(l.Key) + len(l.Value)
			// Match the export byte budget and let a single large leaf
			// from an older archive occupy its own page.
			if len(page) > 0 && (len(page) == cap(page) || pageBytes+leafBytes > MaxChunkBytes) {
				if err := stage.AppendPage(page, page[len(page)-1].Key, false, ""); err != nil {
					return err
				}
				clear(page)
				page = page[:0]
				pageBytes = 0
			}
			page = append(page, l)
			pageBytes += leafBytes
			return nil
		})
		if err != nil {
			return nil, err
		}
		if err := stage.AppendPage(page, nil, true, ""); err != nil {
			return nil, err
		}
	}
	if err := stage.VerifyRoot(); err != nil {
		return nil, fmt.Errorf("staged archive: %w", err)
	}
	return stage, nil
}
