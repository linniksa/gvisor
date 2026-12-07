// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sys

import (
	"fmt"
	"strings"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/kernfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
)

// sysDirTree is a mutable sysfs directory, keyed by entry name, that
// snapshot-based sysfs sources (RDMA and AMD GPUs) populate before it is
// converted into kernfs inodes, which are sealed once created. Sharing one
// tree lets the sources merge directories that they both populate, such as a
// PCI root complex or bridge above both an RDMA NIC and an AMD GPU.
//
// Every entry name is used by at most one kind of entry (subdirectory,
// static file, host-backed file, error file or symlink); insertions that
// would violate this fail, in either order.
type sysDirTree struct {
	children  map[string]*sysDirTree
	files     map[string]string // static file contents
	hostFiles map[string]string // file name -> host path read at access time
	errFiles  map[string]int32  // file name -> errno every read fails with
	symlinks  map[string]string // link name -> relative target
}

func newSysDirTree() *sysDirTree {
	return &sysDirTree{
		children:  map[string]*sysDirTree{},
		files:     map[string]string{},
		hostFiles: map[string]string{},
		errFiles:  map[string]int32{},
		symlinks:  map[string]string{},
	}
}

// entryKind returns the kind of the entry named name in t, or "" if there is
// none.
func (t *sysDirTree) entryKind(name string) string {
	if _, ok := t.children[name]; ok {
		return "directory"
	}
	if _, ok := t.files[name]; ok {
		return "file"
	}
	if _, ok := t.hostFiles[name]; ok {
		return "host file"
	}
	if _, ok := t.errFiles[name]; ok {
		return "error file"
	}
	if _, ok := t.symlinks[name]; ok {
		return "symlink"
	}
	return ""
}

// entryNames returns the names of all entries of t, of any kind.
func (t *sysDirTree) entryNames() []string {
	var names []string
	for name := range t.children {
		names = append(names, name)
	}
	for _, m := range []map[string]string{t.files, t.hostFiles, t.symlinks} {
		for name := range m {
			names = append(names, name)
		}
	}
	for name := range t.errFiles {
		names = append(names, name)
	}
	return names
}

// getDir returns the subdirectory at relPath (slash-separated), creating
// missing directories. It fails if a component of relPath already names a
// non-directory entry.
func (t *sysDirTree) getDir(relPath string) (*sysDirTree, error) {
	cur := t
	for _, part := range strings.Split(relPath, "/") {
		if part == "" {
			continue
		}
		next, ok := cur.children[part]
		if !ok {
			if kind := cur.entryKind(part); kind != "" {
				return nil, fmt.Errorf("sysfs entry %q of %q is a %s, not a directory", part, relPath, kind)
			}
			next = newSysDirTree()
			cur.children[part] = next
		}
		cur = next
	}
	return cur, nil
}

// lookup returns the subdirectory at relPath (slash-separated), or nil if it
// does not exist.
func (t *sysDirTree) lookup(relPath string) *sysDirTree {
	cur := t
	for _, part := range strings.Split(relPath, "/") {
		if part == "" {
			continue
		}
		next, ok := cur.children[part]
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}

// addEntry adds value to m (the map of entries of kind kind of t) under name.
// It fails if name is used by an entry of another kind. If name is already in
// m, it fails unless allowIdentical is true and the existing value is value;
// allowIdentical is used for entries that several sources may legitimately
// describe, such as the attributes of a shared PCI device.
func addEntry[V comparable](t *sysDirTree, m map[string]V, kind, name string, value V, allowIdentical bool) error {
	if old, ok := m[name]; ok {
		if allowIdentical && old == value {
			return nil
		}
		return fmt.Errorf("conflicting sysfs %s %q: %v and %v", kind, name, old, value)
	}
	if other := t.entryKind(name); other != "" {
		return fmt.Errorf("sysfs %s %q conflicts with an existing %s", kind, name, other)
	}
	m[name] = value
	return nil
}

// addFile adds a static file named name with contents data.
func (t *sysDirTree) addFile(name, data string, allowIdentical bool) error {
	return addEntry(t, t.files, "file", name, data, allowIdentical)
}

// addHostFile adds a file named name whose contents are read from host file
// hostPath at access time.
func (t *sysDirTree) addHostFile(name, hostPath string, allowIdentical bool) error {
	return addEntry(t, t.hostFiles, "host file", name, hostPath, allowIdentical)
}

// addErrFile adds a file named name whose reads fail with errno.
func (t *sysDirTree) addErrFile(name string, errno int32, allowIdentical bool) error {
	return addEntry(t, t.errFiles, "error file", name, errno, allowIdentical)
}

// addSymlink adds a symlink named name with target target.
func (t *sysDirTree) addSymlink(name, target string, allowIdentical bool) error {
	return addEntry(t, t.symlinks, "symlink", name, target, allowIdentical)
}

// buildSysEntries converts the entries of t, other than skip, into kernfs
// inodes.
func (fs *filesystem) buildSysEntries(ctx context.Context, creds *auth.Credentials, t *sysDirTree, skip string) map[string]kernfs.Inode {
	entries := map[string]kernfs.Inode{}
	for name, val := range t.files {
		entries[name] = fs.newStaticFile(ctx, creds, defaultSysMode, val)
	}
	for name, hostPath := range t.hostFiles {
		// Read from host sysfs at file-read time via openat(-1, ...,
		// O_RDONLY|O_NOFOLLOW) (sys.hostFile.Generate); the rdmaproxy seccomp
		// filter allows that openat.
		entries[name] = fs.newHostFile(ctx, creds, defaultSysMode, hostPath)
	}
	for name, errno := range t.errFiles {
		entries[name] = fs.newErrorFile(ctx, creds, defaultSysMode, errno)
	}
	for name, target := range t.symlinks {
		entries[name] = kernfs.NewStaticSymlink(ctx, creds, linux.UNNAMED_MAJOR, fs.devMinor, fs.NextIno(), target)
	}
	for name, child := range t.children {
		if name != skip {
			entries[name] = fs.buildSysDir(ctx, creds, child)
		}
	}
	return entries
}

// buildSysDir converts t into a kernfs directory.
func (fs *filesystem) buildSysDir(ctx context.Context, creds *auth.Credentials, t *sysDirTree) kernfs.Inode {
	return fs.newDir(ctx, creds, defaultSysDirMode, fs.buildSysEntries(ctx, creds, t, ""))
}

// graftSysTree converts the entries of tree's subdirectory at relPath (if
// any), other than skip, into kernfs inodes in dst, which holds the entries
// of the same /sys directory that were populated by other (non-tree) sources.
// It fails if both populate the same entry, since sealed kernfs subtrees
// cannot be merged.
func (fs *filesystem) graftSysTree(ctx context.Context, creds *auth.Credentials, tree *sysDirTree, relPath, skip string, dst map[string]kernfs.Inode) error {
	t := tree.lookup(relPath)
	if t == nil {
		return nil
	}
	for name, inode := range fs.buildSysEntries(ctx, creds, t, skip) {
		if _, ok := dst[name]; ok {
			return fmt.Errorf("conflicting sources populate /sys/%s/%s", relPath, name)
		}
		dst[name] = inode
	}
	return nil
}
