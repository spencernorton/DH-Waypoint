package processors

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"gopkg.in/yaml.v3"
)

// editPluginFile returns f with the supplied settings changed. Everything
// else in the file, comments included, stays.
func editPluginFile(f scannedPlugin, c v1.PluginControl) (scannedPlugin, error) {
	unsupported := fmt.Errorf("%w: unsupported_plugin_file", ErrRegistration)
	dec := yaml.NewDecoder(bytes.NewReader(f.data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return f, unsupported
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return f, unsupported // a second document would be lost
	}
	root := doc.Content[0]
	want := f.spec.Write()
	enabled := f.spec.Enabled
	if c.Enabled != nil {
		enabled = *c.Enabled
		setKey(root, "enabled", enabled)
	}
	if c.State != nil {
		want.State = *c.State
		setKey(root, "state", want.State)
	}
	if c.Mode != nil {
		want.Mode = *c.Mode
		setKey(root, "mode", want.Mode)
	}
	if c.Priority != nil {
		want.Priority = *c.Priority
		setKey(root, "priority", want.Priority)
	}
	if c.Selector != nil {
		if want.Selector = c.Selector; c.Selector.IsEmpty() {
			dropKey(root, "selector")
		} else {
			setKey(root, "selector", plain(c.Selector))
		}
	}
	if c.Learning != nil {
		if want.Learning = c.Learning; !c.Learning.Enabled {
			dropKey(root, "learning")
		} else {
			setKey(root, "learning", plain(c.Learning))
		}
	}
	if c.Configuration != nil {
		want.Configuration = c.Configuration
		setKey(root, "configuration", plain(c.Configuration))
	}
	if err := validateWrite(want); err != nil {
		return f, ErrControl
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if enc.Encode(&doc) != nil || enc.Close() != nil {
		return f, unsupported
	}
	changed := f
	changed.data = out.Bytes()
	var err error
	if changed.spec, err = parsePluginFile(f.spec.Path, changed.data); err != nil {
		return f, unsupported
	}
	// Anchors and aliases can make an edit reach further than intended.
	got := changed.spec
	if len(changed.data) > 64*1024 || got.ID != f.id || got.Enabled != enabled || !got.sameSettings(Entry{
		ID: f.id, Driver: want.Driver, Endpoint: want.Endpoint, AuthEnv: want.AuthEnv, Mode: want.Mode, State: want.State,
		Priority: want.Priority, Selector: want.Selector, Learning: want.Learning, Configuration: want.Configuration,
	}) {
		return f, unsupported
	}
	return changed, nil
}

// plain turns a JSON-shaped value into maps, slices and scalars, keeping
// whole numbers whole.
func plain(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if dec.Decode(&out) != nil {
		return nil
	}
	return plainNumbers(out)
}

func plainNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k := range x {
			x[k] = plainNumbers(x[k])
		}
	case []any:
		for i := range x {
			x[i] = plainNumbers(x[i])
		}
	case json.Number:
		if n, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			return n
		}
		n, _ := x.Float64()
		return n
	}
	return v
}

func setKey(m *yaml.Node, key string, value any) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = mergeNode(m.Content[i+1], value)
			return
		}
	}
	m.Content = append(m.Content, freshNode(key), freshNode(value))
}

func dropKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func freshNode(value any) *yaml.Node {
	n := &yaml.Node{}
	if err := n.Encode(value); err != nil {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	}
	return n
}

// mergeNode returns old with the content of value. Parts that stay equal
// keep their nodes and so their comments and quoting.
func mergeNode(old *yaml.Node, value any) *yaml.Node {
	if nodeEquals(old, value) {
		return old
	}
	switch want := value.(type) {
	case map[string]any:
		if old.Kind != yaml.MappingNode {
			break
		}
		kept := make([]*yaml.Node, 0, len(old.Content))
		present := map[string]bool{}
		for i := 0; i+1 < len(old.Content); i += 2 {
			key := old.Content[i].Value
			if v, ok := want[key]; ok {
				present[key] = true
				kept = append(kept, old.Content[i], mergeNode(old.Content[i+1], v))
			}
		}
		old.Content = kept
		added := freshNode(want)
		for i := 0; i+1 < len(added.Content); i += 2 {
			if !present[added.Content[i].Value] {
				old.Content = append(old.Content, added.Content[i], added.Content[i+1])
			}
		}
		if len(present) == 0 {
			old.Style = 0
		}
		return old
	case []any:
		if old.Kind != yaml.SequenceNode {
			break
		}
		next := make([]*yaml.Node, 0, len(want))
		used := make([]bool, len(old.Content))
		for _, v := range want {
			node := (*yaml.Node)(nil)
			for i, o := range old.Content {
				if !used[i] && (nodeEquals(o, v) || sameID(o, v)) {
					used[i] = true
					node = mergeNode(o, v)
					break
				}
			}
			if node == nil {
				node = freshNode(v)
			}
			next = append(next, node)
		}
		old.Content = next
		return old
	}
	n := freshNode(value)
	n.HeadComment, n.LineComment, n.FootComment = old.HeadComment, old.LineComment, old.FootComment
	return n
}

func nodeEquals(n *yaml.Node, value any) bool {
	var v any
	if n.Decode(&v) != nil {
		return false
	}
	a, errA := json.Marshal(v)
	b, errB := json.Marshal(value)
	return errA == nil && errB == nil && bytes.Equal(canonical(a), canonical(b))
}

// sameID recognizes a changed element of a list, such as a rule.
func sameID(n *yaml.Node, value any) bool {
	want, ok := value.(map[string]any)
	if !ok || n.Kind != yaml.MappingNode {
		return false
	}
	id, ok := want["id"].(string)
	if !ok {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "id" {
			return n.Content[i+1].Value == id
		}
	}
	return false
}

// replacePluginFile replaces the file in one step, unless somebody changed it
// since it was read.
func replacePluginFile(path string, expected, data []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		return ErrRevision
	}
	if !info.Mode().IsRegular() {
		return ErrFolderReadOnly // a link or a mounted file cannot be replaced
	}
	now, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(now, expected) {
		return ErrRevision
	}
	if bytes.Equal(now, data) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return readOnly(err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return readOnly(os.Rename(tmp.Name(), path))
}

func readOnly(err error) error {
	for _, code := range []error{os.ErrPermission, syscall.EROFS, syscall.EBUSY} {
		if errors.Is(err, code) {
			return ErrFolderReadOnly
		}
	}
	return err
}
