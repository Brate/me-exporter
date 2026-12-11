package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"me_exporter/config"
)

const defaultAuthFile = "/etc/brate/me-auth.yaml"

// authFile is the exporter auth file as a YAML node tree. Edits on the tree
// keep comments, the order of entries and fields such as disable_keep_alive.
type authFile struct {
	path string
	doc  yaml.Node
	list *yaml.Node // the sequence under "auth"
}

// loadAuthFile reads path. If create is true, a missing file gives an empty list.
func loadAuthFile(path string, create bool) (*authFile, error) {
	buf, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && create {
		buf = nil
	} else if err != nil {
		return nil, err
	}
	f := &authFile{path: path}
	// yaml.v3 parse errors give a line number and no file content.
	if err := yaml.Unmarshal(buf, &f.doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if f.doc.Kind == 0 {
		f.doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := f.doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: top level is not a mapping", path)
	}
	if f.list = mapValue(root, "auth"); f.list == nil {
		f.list = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, scalar("auth"), f.list)
	}
	if f.list.Kind == yaml.ScalarNode && f.list.Tag == "!!null" {
		*f.list = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", HeadComment: f.list.HeadComment, LineComment: f.list.LineComment}
	}
	if f.list.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s: auth is not a list", path)
	}
	return f, nil
}

// entries decodes each entry. An entry that does not decode is an error
// with its position only, because a decode error can quote a value.
func (f *authFile) entries() ([]config.AuthEntry, error) {
	out := make([]config.AuthEntry, 0, len(f.list.Content))
	for i, item := range f.list.Content {
		var e config.AuthEntry
		if item.Kind != yaml.MappingNode || item.Decode(&e) != nil {
			return nil, fmt.Errorf("%s: entry %d is not a valid auth entry", f.path, i+1)
		}
		out = append(out, e)
	}
	return out, nil
}

func (f *authFile) find(instance string) *yaml.Node {
	for _, item := range f.list.Content {
		if v := mapValue(item, "instance"); v != nil && v.Value == instance {
			return item
		}
	}
	return nil
}

// upsert sets url and hash of instance and adds the entry if it is missing.
func (f *authFile) upsert(instance, url, hash string) {
	item := f.find(instance)
	if item == nil {
		item = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setField(item, "instance", instance)
		f.list.Content = append(f.list.Content, item)
	}
	setField(item, "url", url)
	setField(item, "hash", hash)
}

// setHash changes the hash of an existing entry.
func (f *authFile) setHash(instance, hash string) bool {
	item := f.find(instance)
	if item == nil {
		return false
	}
	setField(item, "hash", hash)
	return true
}

func (f *authFile) remove(instance string) bool {
	for i, item := range f.list.Content {
		if v := mapValue(item, "instance"); v != nil && v.Value == instance {
			f.list.Content = append(f.list.Content[:i], f.list.Content[i+1:]...)
			return true
		}
	}
	return false
}

// save writes a temporary file in the same directory and renames it over
// the old file. The file has mode 0600 and, for root, owner root:root.
func (f *authFile) save() (err error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&f.doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), "."+filepath.Base(f.path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err = tmp.Chown(0, 0); err != nil {
			return err
		}
	}
	if _, err = tmp.Write(buf.Bytes()); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.path)
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setField(m *yaml.Node, key, value string) {
	if v := mapValue(m, key); v != nil {
		v.Kind, v.Tag, v.Style, v.Value, v.Content = yaml.ScalarNode, "!!str", 0, value, nil
		return
	}
	m.Content = append(m.Content, scalar(key), scalar(value))
}

func scalar(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}
