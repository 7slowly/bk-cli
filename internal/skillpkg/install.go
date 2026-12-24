/*
 * TencentBlueKing is pleased to support the open source community by making
 * 蓝鲸智云 - bk-cli (BlueKing - Cli) available.
 * Copyright (C) Tencent. All rights reserved.
 * Licensed under the MIT License (the "License"); you may not use this file except
 * in compliance with the License. You may obtain a copy of the License at
 *
 *     http://opensource.org/licenses/MIT
 *
 * Unless required by applicable law or agreed to in writing, software distributed under
 * the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND,
 * either express or implied. See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * We undertake not to change the open source license (MIT license) applicable
 * to the current version of the project delivered to anyone in the future.
 */

package skillpkg

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Metadata records provenance written by Install. Hash covers package contents
// and executable bits, excluding this record. Mode is always "install" and
// Target is the absolute installed package directory. It is informational;
// unchanged detection verifies the actual contents and supplied provenance.
type Metadata struct {
	Source  string `json:"source"`
	Version string `json:"version"`
	Name    string `json:"name"`
	Hash    string `json:"hash"`
	Target  string `json:"target"`
	Mode    string `json:"mode"`
}

// Extract writes an untracked package to <dir>/<Name>. Existing directories
// require force, even when their contents match. The complete new tree is staged
// before the old tree is moved aside; failed publication restores the old tree.
func (p *Package) Extract(dir string, force bool) (Result, error) {
	return p.materialize(dir, force, nil)
}

// Install writes a tracked package to <dir>/<Name>. Without force, an existing
// directory is unchanged only if metadata, source, version and actual content
// match. Changed content/provenance or an untracked directory requires force.
func (p *Package) Install(dir string, force bool, source, version string) (Result, error) {
	if strings.TrimSpace(source) == "" {
		return Result{}, errors.New("install source must not be empty")
	}
	return p.materialize(dir, force, &Metadata{Source: source, Version: version})
}

// Update replaces an existing tracked package in <dir>/<Name>. Without force,
// the target must already exist, carry valid tracking metadata for the same
// source, and match the recorded content hash on disk; identical version and
// content returns StatusUnchanged. Local edits return ErrLocallyModified.
func (p *Package) Update(dir string, force bool, source, version string) (Result, error) {
	if strings.TrimSpace(source) == "" {
		return Result{}, errors.New("install source must not be empty")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snapshot == nil {
		return Result{}, os.ErrClosed
	}
	absolute, err := ExpandPath(dir)
	if err != nil {
		return Result{}, err
	}
	root, err := openDirectory(absolute, false)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = root.Close() }()
	targetPath := filepath.Join(absolute, p.name)
	info, err := root.Lstat(p.name)
	if err != nil {
		return Result{}, err
	}
	result := Result{Name: p.name, Path: targetPath, Hash: p.hash, Files: p.files}
	if !force {
		unchanged, verifyErr := p.verifyUpdatable(root, info, targetPath, source, version)
		if verifyErr != nil {
			return Result{}, verifyErr
		}
		if unchanged {
			result.Status = StatusUnchanged
			return result, nil
		}
	}
	overwritten, err := p.stageAndPublish(root, targetPath, true, &Metadata{Source: source, Version: version})
	if err != nil {
		return Result{}, err
	}
	result.Overwritten = overwritten
	result.Status = StatusUpdated
	return result, nil
}

func (p *Package) verifyUpdatable(
	root *os.Root,
	info fs.FileInfo,
	targetPath, source, version string,
) (bool, error) {
	childRoot, err := openChildDirectory(root, p.name, info)
	if err != nil {
		return false, err
	}
	defer func() { _ = childRoot.Close() }()
	meta, err := readTrackedMetadata(childRoot, p.name, targetPath)
	if err != nil {
		return false, err
	}
	if meta.Source != source {
		return false, fmt.Errorf("%w: expected %q, found %q", ErrSourceMismatch, source, meta.Source)
	}
	installed, err := snapshotLocal(childRoot, p.name, snapshotOptions{
		excludeMetadata: true,
		normalized:      true,
	})
	if err != nil {
		return false, fmt.Errorf("%w: %s", ErrLocallyModified, targetPath)
	}
	installedHash := installed.hash
	_ = installed.Close()
	if installedHash != meta.Hash {
		return false, fmt.Errorf("%w: %s", ErrLocallyModified, targetPath)
	}
	return meta.Version == version && installedHash == p.hash, nil
}

// ReadInstalled reads and validates the tracking metadata of <dir>/<name>.
func ReadInstalled(dir, name string) (Metadata, error) {
	if name == "" || strings.Contains(name, "/") {
		return Metadata{}, invalid("skill name must be a single safe path component")
	}
	if _, err := safePackagePath(name, false); err != nil {
		return Metadata{}, err
	}
	absolute, err := ExpandPath(dir)
	if err != nil {
		return Metadata{}, err
	}
	root, err := openDirectory(absolute, false)
	if err != nil {
		return Metadata{}, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil {
		return Metadata{}, err
	}
	childRoot, err := openChildDirectory(root, name, info)
	if err != nil {
		return Metadata{}, err
	}
	defer func() { _ = childRoot.Close() }()
	return readTrackedMetadata(childRoot, name, filepath.Join(absolute, name))
}

// ListInstalled returns tracking metadata for all tracked skill directories directly
// under dir, sorted by skill name. Missing dir returns an empty slice without error.
func ListInstalled(dir string) ([]Metadata, error) {
	absolute, err := ExpandPath(dir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(absolute); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	root, err := openDirectory(absolute, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var items []Metadata
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() {
			continue
		}
		childRoot, err := openChildDirectory(root, name, info)
		if err != nil {
			continue
		}
		_, metaStatErr := childRoot.Lstat(MetadataFilename)
		if errors.Is(metaStatErr, fs.ErrNotExist) {
			_ = childRoot.Close()
			continue
		}
		meta, metaErr := readMetadata(childRoot, name)
		_ = childRoot.Close()
		if metaErr != nil {
			return nil, fmt.Errorf("read installed skill %q: %w", name, metaErr)
		}
		items = append(items, meta)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

func readTrackedMetadata(childRoot *os.Root, name, targetPath string) (Metadata, error) {
	if _, err := childRoot.Lstat(MetadataFilename); errors.Is(err, fs.ErrNotExist) {
		return Metadata{}, fmt.Errorf("%w: %s", ErrNotTracked, targetPath)
	}
	return readMetadata(childRoot, name)
}

func (p *Package) materialize(dir string, force bool, metadata *Metadata) (Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snapshot == nil {
		return Result{}, os.ErrClosed
	}
	absolute, err := ExpandPath(dir)
	if err != nil {
		return Result{}, err
	}
	root, err := openDirectory(absolute, true)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = root.Close() }()
	result := Result{Name: p.name, Path: filepath.Join(absolute, p.name), Hash: p.hash, Files: p.files}
	exists, err := targetInfo(root, p.name, true)
	if err != nil {
		return Result{}, err
	}
	if exists && metadata != nil && !force {
		if p.unchanged(root, *metadata) {
			result.Status = StatusUnchanged
			return result, nil
		}
	}
	if exists && !force {
		return Result{}, fmt.Errorf("%w: %s (use force to replace)", ErrTargetExists, result.Path)
	}
	overwritten, err := p.stageAndPublish(root, result.Path, force, metadata)
	if err != nil {
		return Result{}, err
	}
	result.Overwritten = overwritten
	if metadata != nil {
		result.Status = StatusInstalled
	}
	return result, nil
}

func (p *Package) stageAndPublish(root *os.Root, targetPath string, force bool, metadata *Metadata) (bool, error) {
	stage, err := stageDirectory(root)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.RemoveAll(stage) }()
	stageRoot, err := root.OpenRoot(stage)
	if err != nil {
		return false, err
	}
	writeErr := p.write(stageRoot)
	if metadata != nil && writeErr == nil {
		metadata.Name, metadata.Hash = p.name, p.hash
		metadata.Target, metadata.Mode = targetPath, "install"
		data, marshalErr := json.MarshalIndent(metadata, "", "  ")
		if marshalErr != nil {
			writeErr = marshalErr
		} else {
			writeErr = writeFile(stageRoot, MetadataFilename, strings.NewReader(string(data)+"\n"), 0o644)
		}
	}
	if writeErr == nil {
		writeErr = stageRoot.Chmod(".", 0o755)
	}
	closeErr := stageRoot.Close()
	if writeErr != nil || closeErr != nil {
		return false, errors.Join(writeErr, closeErr)
	}
	return replaceDirectory(root, stage, p.name, force, root.Rename)
}

func (p *Package) write(root *os.Root) error {
	for _, e := range p.entries {
		if e.mode.IsDir() {
			if err := root.MkdirAll(filepath.FromSlash(e.name), 0o755); err != nil {
				return err
			}
			if err := root.Chmod(filepath.FromSlash(e.name), 0o755); err != nil {
				return err
			}
			continue
		}
		if err := writeFile(
			root,
			filepath.FromSlash(e.name),
			io.NewSectionReader(p.snapshot, e.offset, e.size),
			e.mode,
		); err != nil {
			return err
		}
	}
	return nil
}

func writeFile(root *os.Root, name string, reader io.Reader, mode os.FileMode) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, reader)
	if err == nil {
		err = f.Chmod(mode.Perm())
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// rename is a narrow fault-injection seam for testing publication/rollback with
// real directories, without global state or a fake filesystem.
func replaceDirectory(
	root *os.Root,
	stage, target string,
	force bool,
	rename func(string, string) error,
) (bool, error) {
	exists, err := targetInfo(root, target, true)
	if err != nil {
		return false, err
	}
	if exists && !force {
		return false, fmt.Errorf("%w: %s", ErrTargetExists, target)
	}
	if !exists {
		return false, rename(stage, target)
	}
	backup, err := stageDirectory(root)
	if err != nil {
		return false, err
	}
	// Keep the backup's parent reserved while moving the old target into it.
	old := filepath.Join(backup, "previous")
	if err := rename(target, old); err != nil {
		_ = root.RemoveAll(backup)
		return false, err
	}
	if err := rename(stage, target); err != nil {
		rollbackErr := rename(old, target)
		if rollbackErr != nil {
			return false, errors.Join(
				err,
				fmt.Errorf(
					"restore previous directory from %s: %w",
					filepath.Join(root.Name(), old),
					rollbackErr,
				),
			)
		}
		_ = root.RemoveAll(backup)
		return false, err
	}
	if err := root.RemoveAll(backup); err != nil {
		return true, fmt.Errorf(
			"package published, remove previous directory %s: %w",
			filepath.Join(root.Name(), backup),
			err,
		)
	}
	return true, nil
}

func readMetadata(root *os.Root, name string) (Metadata, error) {
	info, err := root.Lstat(MetadataFilename)
	if err != nil {
		return Metadata{}, err
	}
	if info.Size() > 64<<10 {
		return Metadata{}, invalid("tracking metadata exceeds 64 KiB")
	}
	f, err := openChildRegular(root, MetadataFilename, info)
	if err != nil {
		return Metadata{}, err
	}
	defer func() { _ = f.Close() }()
	var metadata Metadata
	dec := json.NewDecoder(io.LimitReader(f, (64<<10)+1))
	if err := dec.Decode(&metadata); err != nil {
		return Metadata{}, invalid("invalid tracking metadata: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Metadata{}, invalid("trailing tracking metadata")
	}
	_, hashErr := hex.DecodeString(metadata.Hash)
	if hashErr != nil || metadata.Name != name || strings.TrimSpace(metadata.Source) == "" ||
		len(metadata.Hash) != 64 ||
		metadata.Mode != "install" ||
		!filepath.IsAbs(metadata.Target) {
		return Metadata{}, invalid("invalid tracking metadata fields")
	}
	return metadata, nil
}

func (p *Package) unchanged(parent *os.Root, expected Metadata) bool {
	info, err := parent.Lstat(p.name)
	if err != nil {
		return false
	}
	root, err := openChildDirectory(parent, p.name, info)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	metadata, err := readMetadata(root, p.name)
	if err != nil || metadata.Source != expected.Source || metadata.Version != expected.Version ||
		metadata.Hash != p.hash {
		return false
	}
	installed, err := snapshotLocal(root, p.name, snapshotOptions{
		excludeMetadata: true,
		normalized:      p.normalized,
	})
	if err != nil {
		return false
	}
	defer func() { _ = installed.Close() }()
	return installed.hash == p.hash
}
