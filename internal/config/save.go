package config

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"gopkg.in/yaml.v3"
)

// KeyHash returns the stable client-facing identifier for an API key: the
// first 16 hex chars of sha256(key). Safe to expose to browsers — the full
// key can't be reversed from this.
func KeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// MaskKey produces the display form "prefix...suffix" for an API key — first
// 7 chars plus the last 2. Short keys fall back to a generic mask.
func MaskKey(key string) string {
	if len(key) < 10 {
		return "***"
	}
	return key[:7] + "..." + key[len(key)-2:]
}

// MaskSecret is like MaskKey but uses a shorter prefix (4 chars) — appropriate
// for backend credentials that aren't the primary user-facing identifier.
func MaskSecret(v string) string {
	if len(v) < 8 {
		if v == "" {
			return ""
		}
		return "***"
	}
	return v[:4] + "…" + v[len(v)-2:]
}

// GenerateKey produces a cryptographically random API key prefixed "dy-".
// 24 bytes of entropy → 48 hex chars after the prefix.
func GenerateKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "dy-" + hex.EncodeToString(buf), nil
}

// mutateYAML reads the config file as a yaml.Node tree (preserving comments),
// applies mutate to the top-level mapping node, validates the result by
// round-tripping through the Config struct, writes atomically via tmp+rename,
// then reloads the in-memory Config.
func (cs *ConfigStore) mutateYAML(mutate func(root *yaml.Node) error) error {
	cs.writeMu.Lock()
	defer cs.writeMu.Unlock()

	absPath, err := filepath.Abs(cs.path)
	if err != nil {
		return fmt.Errorf("resolving config path: %w", err)
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return fmt.Errorf("reading config: %w", err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("config root is not a document node")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("config root is not a mapping")
	}

	if err := mutate(root); err != nil {
		return err
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("encoding config: %w", err)
	}
	enc.Close()

	// Validate the serialized form by re-parsing and running the same checks
	// Load() would. Catches mutations that produce a valid YAML tree but an
	// invalid Config (e.g. duplicate model name) before touching disk.
	var validated Config
	if err := yaml.Unmarshal(buf.Bytes(), &validated); err != nil {
		return fmt.Errorf("re-parsing config: %w", err)
	}
	if err := finalizeConfig(&validated); err != nil {
		return fmt.Errorf("resulting config is invalid: %w", err)
	}

	// Keep the config group-readable/writable for container deployments where
	// the app UID differs from the host user but both share the config group.
	// Never grant world permissions, and use a unique temp file + fsync before
	// atomic rename.
	const mode = os.FileMode(0o660)

	tmpFile, err := os.CreateTemp(filepath.Dir(absPath), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("creating tmp config: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		tmpFile.Close()
		os.Remove(tmpPath)
	}
	if _, err := tmpFile.Write(buf.Bytes()); err != nil {
		cleanupTmp()
		return fmt.Errorf("writing tmp config: %w", err)
	}
	if err := tmpFile.Chmod(mode); err != nil {
		cleanupTmp()
		return fmt.Errorf("setting tmp config permissions: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		cleanupTmp()
		return fmt.Errorf("syncing tmp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("closing tmp config: %w", err)
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("renaming config: %w", err)
	}

	// Refresh in-memory state immediately so subsequent Get() calls see the
	// new config without waiting for the fsnotify debounce. The later
	// fsnotify-triggered Load() is idempotent.
	if err := cs.Load(); err != nil {
		return fmt.Errorf("reloading after save: %w", err)
	}
	return nil
}

// ─── yaml.Node helpers ───────────────────────────────────────────────────────

func findMappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setMappingValue(m *yaml.Node, key string, value *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = value
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		value,
	)
}

func deleteMappingValue(m *yaml.Node, key string) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func stringNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

func intNode(v int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(v)}
}

func floatNode(v float64) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(v, 'f', -1, 64)}
}

func boolNode(v bool) *yaml.Node {
	if v {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
}

func flowStringSeqNode(values []string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
	for _, v := range values {
		n.Content = append(n.Content, stringNode(v))
	}
	return n
}

// ─── Users (API keys) ────────────────────────────────────────────────────────

// AddKey generates a new random API key and appends it to the config. Returns
// the full key on success — callers should display it to the user exactly
// once and never persist it elsewhere.
func (cs *ConfigStore) AddKey(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if len(name) > 64 {
		return "", fmt.Errorf("name too long (max 64 chars)")
	}

	key, err := GenerateKey()
	if err != nil {
		return "", fmt.Errorf("generating key: %w", err)
	}

	// Extremely unlikely, but check for collision.
	cur := cs.Get()
	for _, k := range cur.Keys {
		if k.Key == key {
			return "", fmt.Errorf("key collision, please retry")
		}
	}

	err = cs.mutateYAML(func(root *yaml.Node) error {
		keysNode := findMappingValue(root, "keys")
		if keysNode == nil {
			keysNode = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			setMappingValue(root, "keys", keysNode)
		}
		if keysNode.Kind != yaml.SequenceNode {
			return fmt.Errorf("keys section is not a sequence")
		}
		entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		entry.Content = append(entry.Content,
			stringNode("key"), stringNode(key),
			stringNode("name"), stringNode(name),
		)
		keysNode.Content = append(keysNode.Content, entry)
		return nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// UpdateKeyModels replaces the allowed-model list for the key identified by
// keyHash. An empty slice clears the restriction (meaning "all models").
func (cs *ConfigStore) UpdateKeyModels(keyHash string, models []string) error {
	cur := cs.Get()
	fullKey := lookupKeyByHash(cur, keyHash)
	if fullKey == "" {
		return fmt.Errorf("key not found")
	}

	known := make(map[string]bool, len(cur.Models))
	for _, m := range cur.Models {
		known[m.Name] = true
	}
	for _, m := range models {
		if !known[m] {
			return fmt.Errorf("unknown model %q", m)
		}
	}

	return cs.mutateYAML(func(root *yaml.Node) error {
		return mutateKeyEntry(root, fullKey, func(entry *yaml.Node) error {
			if len(models) == 0 {
				deleteMappingValue(entry, "models")
			} else {
				setMappingValue(entry, "models", flowStringSeqNode(models))
			}
			return nil
		})
	})
}

// UpdateKeyMaxConcurrent sets how many model requests the key identified by
// keyHash may have in flight at once. 0 removes the limit.
func (cs *ConfigStore) UpdateKeyMaxConcurrent(keyHash string, n int) error {
	if n < 0 || n > MaxKeyConcurrentCeiling {
		return fmt.Errorf("invalid limit: must be between 0 (no limit) and %d", MaxKeyConcurrentCeiling)
	}
	fullKey := lookupKeyByHash(cs.Get(), keyHash)
	if fullKey == "" {
		return fmt.Errorf("key not found")
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		return mutateKeyEntry(root, fullKey, func(entry *yaml.Node) error {
			if n == 0 {
				deleteMappingValue(entry, "max_concurrent")
			} else {
				setMappingValue(entry, "max_concurrent", intNode(n))
			}
			return nil
		})
	})
}

// UpdateKeyDetailedMetrics enables or disables detailed/aggregate metrics on
// /metrics and /v1/metrics for the key identified by keyHash.
func (cs *ConfigStore) UpdateKeyDetailedMetrics(keyHash string, enabled bool) error {
	fullKey := lookupKeyByHash(cs.Get(), keyHash)
	if fullKey == "" {
		return fmt.Errorf("key not found")
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		return mutateKeyEntry(root, fullKey, func(entry *yaml.Node) error {
			if !enabled {
				deleteMappingValue(entry, "detailed_metrics")
			} else {
				setMappingValue(entry, "detailed_metrics", boolNode(true))
			}
			return nil
		})
	})
}

// RenameKey sets the friendly name for the key identified by keyHash.
func (cs *ConfigStore) RenameKey(keyHash, newName string) error {
	if newName == "" {
		return fmt.Errorf("name is required")
	}
	if len(newName) > 64 {
		return fmt.Errorf("name too long (max 64 chars)")
	}
	fullKey := lookupKeyByHash(cs.Get(), keyHash)
	if fullKey == "" {
		return fmt.Errorf("key not found")
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		return mutateKeyEntry(root, fullKey, func(entry *yaml.Node) error {
			setMappingValue(entry, "name", stringNode(newName))
			return nil
		})
	})
}

// RotateKey replaces the secret for the key identified by keyHash with a
// freshly generated one, preserving the entry's name and model allowlist.
// Returns the new full key — callers should display it to the user; the old
// key stops authenticating the moment the config reloads.
func (cs *ConfigStore) RotateKey(keyHash string) (string, error) {
	cur := cs.Get()
	oldKey := lookupKeyByHash(cur, keyHash)
	if oldKey == "" {
		return "", fmt.Errorf("key not found")
	}

	newKey, err := GenerateKey()
	if err != nil {
		return "", fmt.Errorf("generating key: %w", err)
	}
	for _, k := range cur.Keys {
		if k.Key == newKey {
			return "", fmt.Errorf("key collision, please retry")
		}
	}

	err = cs.mutateYAML(func(root *yaml.Node) error {
		return mutateKeyEntry(root, oldKey, func(entry *yaml.Node) error {
			setMappingValue(entry, "key", stringNode(newKey))
			return nil
		})
	})
	if err != nil {
		return "", err
	}
	return newKey, nil
}

// LookupKeyByHash returns the full key whose KeyHash matches, or "" when no
// key matches. Used by the admin reveal/rotate endpoints.
func LookupKeyByHash(cfg *Config, keyHash string) string {
	return lookupKeyByHash(cfg, keyHash)
}

// DeleteKey removes the key identified by keyHash from the config. Refuses
// to delete the last remaining key to avoid locking all API clients out.
func (cs *ConfigStore) DeleteKey(keyHash string) error {
	cur := cs.Get()
	if len(cur.Keys) <= 1 {
		return fmt.Errorf("cannot delete the last remaining key")
	}
	fullKey := lookupKeyByHash(cur, keyHash)
	if fullKey == "" {
		return fmt.Errorf("key not found")
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		keysNode := findMappingValue(root, "keys")
		if keysNode == nil || keysNode.Kind != yaml.SequenceNode {
			return fmt.Errorf("keys section not found")
		}
		for i, entry := range keysNode.Content {
			if entry.Kind != yaml.MappingNode {
				continue
			}
			keyVal := findMappingValue(entry, "key")
			if keyVal == nil || keyVal.Value != fullKey {
				continue
			}
			keysNode.Content = append(keysNode.Content[:i], keysNode.Content[i+1:]...)
			return nil
		}
		return fmt.Errorf("key not found in config file")
	})
}

func lookupKeyByHash(cfg *Config, keyHash string) string {
	for _, k := range cfg.Keys {
		if KeyHash(k.Key) == keyHash {
			return k.Key
		}
	}
	return ""
}

// mutateKeyEntry finds the key sequence entry in root whose "key" field matches
// fullKey and applies fn to it. Returns error if the entry isn't found.
func mutateKeyEntry(root *yaml.Node, fullKey string, fn func(*yaml.Node) error) error {
	keysNode := findMappingValue(root, "keys")
	if keysNode == nil || keysNode.Kind != yaml.SequenceNode {
		return fmt.Errorf("keys section not found")
	}
	for _, entry := range keysNode.Content {
		if entry.Kind != yaml.MappingNode {
			continue
		}
		keyVal := findMappingValue(entry, "key")
		if keyVal == nil || keyVal.Value != fullKey {
			continue
		}
		return fn(entry)
	}
	return fmt.Errorf("key not found in config file")
}

// ─── Models ──────────────────────────────────────────────────────────────────

// AddAlias adds a single-level alias for an existing configured chat model.
func (cs *ConfigStore) AddAlias(alias, target string) error {
	if alias == "" {
		return fmt.Errorf("alias is required")
	}
	if target == "" {
		return fmt.Errorf("target is required")
	}
	cur := cs.Get()
	if FindModel(cur, alias) != nil {
		return fmt.Errorf("alias %q conflicts with model name", alias)
	}
	if _, exists := cur.Aliases[alias]; exists {
		return fmt.Errorf("alias %q already exists", alias)
	}
	if _, isAlias := cur.Aliases[target]; isAlias {
		return fmt.Errorf("alias %q may not target alias %q", alias, target)
	}
	if FindModel(cur, target) == nil {
		return fmt.Errorf("alias %q references unknown model %q", alias, target)
	}

	return cs.mutateYAML(func(root *yaml.Node) error {
		aliases := findMappingValue(root, "aliases")
		if aliases == nil {
			aliases = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setMappingValue(root, "aliases", aliases)
		}
		if aliases.Kind != yaml.MappingNode {
			return fmt.Errorf("aliases section is not a mapping")
		}
		setMappingValue(aliases, alias, stringNode(target))
		return nil
	})
}

// DeleteAlias removes an existing model alias.
func (cs *ConfigStore) DeleteAlias(alias string) error {
	if alias == "" {
		return fmt.Errorf("alias is required")
	}
	if _, exists := cs.Get().Aliases[alias]; !exists {
		return fmt.Errorf("alias %q not found", alias)
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		aliases := findMappingValue(root, "aliases")
		if aliases == nil || aliases.Kind != yaml.MappingNode {
			return fmt.Errorf("aliases section not found")
		}
		deleteMappingValue(aliases, alias)
		if len(aliases.Content) == 0 {
			deleteMappingValue(root, "aliases")
		}
		return nil
	})
}

// UpdateAlias changes an existing alias target without briefly removing the
// alias from the configuration.
func (cs *ConfigStore) UpdateAlias(alias, target string) error {
	if alias == "" {
		return fmt.Errorf("alias is required")
	}
	if target == "" {
		return fmt.Errorf("target is required")
	}
	cur := cs.Get()
	if _, exists := cur.Aliases[alias]; !exists {
		return fmt.Errorf("alias %q not found", alias)
	}
	if FindModel(cur, target) == nil {
		return fmt.Errorf("alias %q references unknown model %q", alias, target)
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		aliases := findMappingValue(root, "aliases")
		if aliases == nil || aliases.Kind != yaml.MappingNode {
			return fmt.Errorf("aliases section not found")
		}
		setMappingValue(aliases, alias, stringNode(target))
		return nil
	})
}

// AddModel appends a new model to the config.
func (cs *ConfigStore) AddModel(m ModelConfig) error {
	if m.Name == "" {
		return fmt.Errorf("model name is required")
	}
	cur := cs.Get()
	for _, existing := range cur.Models {
		if existing.Name == m.Name {
			return fmt.Errorf("model %q already exists", m.Name)
		}
	}
	if _, exists := cur.Aliases[m.Name]; exists {
		return fmt.Errorf("model %q conflicts with alias", m.Name)
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		modelsNode := findMappingValue(root, "models")
		if modelsNode == nil {
			modelsNode = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			setMappingValue(root, "models", modelsNode)
		}
		if modelsNode.Kind != yaml.SequenceNode {
			return fmt.Errorf("models section is not a sequence")
		}
		modelsNode.Content = append(modelsNode.Content, modelConfigNode(m))
		return nil
	})
}

// UpdateModel replaces the model identified by originalName with m. If
// m.Name != originalName, the model is renamed (new name must be unique).
func (cs *ConfigStore) UpdateModel(originalName string, m ModelConfig) error {
	if m.Name == "" {
		return fmt.Errorf("model name is required")
	}
	cur := cs.Get()
	found := false
	for _, existing := range cur.Models {
		if existing.Name == originalName {
			found = true
			// The admin form has no editor for thinking_off or extra_body;
			// keep what the operator wrote in the YAML file.
			if len(m.ThinkingOff) == 0 {
				m.ThinkingOff = existing.ThinkingOff
			}
			if len(m.ExtraBody) == 0 {
				m.ExtraBody = existing.ExtraBody
			}
			if m.MetricsPath == "" {
				m.MetricsPath = existing.MetricsPath
			}
			break
		}
	}
	if !found {
		return fmt.Errorf("model %q not found", originalName)
	}
	if m.Name != originalName {
		for _, existing := range cur.Models {
			if existing.Name == m.Name {
				return fmt.Errorf("model %q already exists", m.Name)
			}
		}
		if _, exists := cur.Aliases[m.Name]; exists {
			return fmt.Errorf("model %q conflicts with alias", m.Name)
		}
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		modelsNode := findMappingValue(root, "models")
		if modelsNode == nil || modelsNode.Kind != yaml.SequenceNode {
			return fmt.Errorf("models section not found")
		}
		for i, entry := range modelsNode.Content {
			if entry.Kind != yaml.MappingNode {
				continue
			}
			nameVal := findMappingValue(entry, "name")
			if nameVal == nil || nameVal.Value != originalName {
				continue
			}
			modelsNode.Content[i] = modelConfigNode(m)
			if m.Name != originalName {
				renameModelReferences(root, originalName, m.Name)
			}
			return nil
		}
		return fmt.Errorf("model %q not found in config file", originalName)
	})
}

func renameModelReferences(root *yaml.Node, oldName, newName string) {
	renameKeyModelReferences(root, oldName, newName)
	if aliases := findMappingValue(root, "aliases"); aliases != nil && aliases.Kind == yaml.MappingNode {
		for i := 1; i < len(aliases.Content); i += 2 {
			if aliases.Content[i].Value == oldName {
				aliases.Content[i].Value = newName
			}
		}
	}
	if processors := findMappingValue(root, "processors"); processors != nil {
		for _, field := range []string{"vision", "audio", "ocr"} {
			if value := findMappingValue(processors, field); value != nil && value.Value == oldName {
				value.Value = newName
			}
		}
	}
	if autoMode := findMappingValue(root, "auto_mode"); autoMode != nil {
		if value := findMappingValue(autoMode, "model"); value != nil && value.Value == oldName {
			value.Value = newName
		}
	}
	models := findMappingValue(root, "models")
	if models == nil || models.Kind != yaml.SequenceNode {
		return
	}
	for _, entry := range models.Content {
		processors := findMappingValue(entry, "processors")
		if processors == nil {
			continue
		}
		for _, field := range []string{"vision", "ocr"} {
			if value := findMappingValue(processors, field); value != nil && value.Value == oldName {
				value.Value = newName
			}
		}
	}
}

// DeleteModel removes the named model. If force is false and the model is
// referenced by keys or processors, the delete is refused with a descriptive
// error listing the referrers.
func (cs *ConfigStore) DeleteModel(name string, force bool) error {
	cur := cs.Get()
	if !force {
		refs := modelReferrers(cur, name)
		if len(refs) > 0 {
			return fmt.Errorf("model %q is referenced by: %v", name, refs)
		}
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		modelsNode := findMappingValue(root, "models")
		if modelsNode == nil || modelsNode.Kind != yaml.SequenceNode {
			return fmt.Errorf("models section not found")
		}
		for i, entry := range modelsNode.Content {
			if entry.Kind != yaml.MappingNode {
				continue
			}
			nameVal := findMappingValue(entry, "name")
			if nameVal == nil || nameVal.Value != name {
				continue
			}
			modelsNode.Content = append(modelsNode.Content[:i], modelsNode.Content[i+1:]...)
			// Force-delete also needs to strip references to this model from
			// key allow-lists; otherwise validateConfig will reject the save.
			if force {
				stripModelReferences(root, name)
			}
			return nil
		}
		return fmt.Errorf("model %q not found in config file", name)
	})
}

func modelReferrers(cfg *Config, name string) []string {
	var refs []string
	for alias, target := range cfg.Aliases {
		if target == name {
			refs = append(refs, "alias "+alias)
		}
	}
	for _, k := range cfg.Keys {
		for _, m := range k.Models {
			if m == name {
				label := k.Name
				if label == "" {
					label = "key " + MaskKey(k.Key)
				}
				refs = append(refs, label)
				break
			}
		}
	}
	for _, j := range cfg.Enrollment.JoinKeys {
		for _, m := range j.Models {
			if m == name {
				refs = append(refs, "join key "+j.Name)
				break
			}
		}
	}
	if cfg.AutoMode != nil && cfg.AutoMode.Model == name {
		refs = append(refs, "auto_mode.model")
	}
	if d := cfg.ClientDefaults; d != nil {
		for _, f := range []struct{ label, name string }{
			{"main", d.Main}, {"opus", d.Opus}, {"small", d.Small},
			{"decision", d.Decision}, {"vision", d.Vision}, {"codex", d.Codex},
		} {
			if f.name == name {
				refs = append(refs, "client_defaults."+f.label)
			}
		}
	}
	if cfg.Processors.Vision == name {
		refs = append(refs, "processors.vision")
	}
	if cfg.Processors.Audio == name {
		refs = append(refs, "processors.audio")
	}
	if cfg.Processors.OCR == name {
		refs = append(refs, "processors.ocr")
	}
	for _, m := range cfg.Models {
		if m.Processors == nil {
			continue
		}
		if m.Processors.Vision == name {
			refs = append(refs, "models."+m.Name+".processors.vision")
		}
		if m.Processors.OCR == name {
			refs = append(refs, "models."+m.Name+".processors.ocr")
		}
	}
	return refs
}

// stripModelReferences removes all occurrences of modelName from key allow-lists
// and unsets processor fields that point at it. Used only when force-deleting.
func stripModelReferences(root *yaml.Node, modelName string) {
	aliases := findMappingValue(root, "aliases")
	if aliases != nil && aliases.Kind == yaml.MappingNode {
		for i := len(aliases.Content) - 2; i >= 0; i -= 2 {
			if aliases.Content[i+1].Value == modelName {
				aliases.Content = append(aliases.Content[:i], aliases.Content[i+2:]...)
			}
		}
		if len(aliases.Content) == 0 {
			deleteMappingValue(root, "aliases")
		}
	}
	keysNode := findMappingValue(root, "keys")
	if keysNode != nil && keysNode.Kind == yaml.SequenceNode {
		for _, entry := range keysNode.Content {
			if entry.Kind != yaml.MappingNode {
				continue
			}
			modelsVal := findMappingValue(entry, "models")
			if modelsVal == nil || modelsVal.Kind != yaml.SequenceNode {
				continue
			}
			filtered := modelsVal.Content[:0]
			for _, child := range modelsVal.Content {
				if child.Value != modelName {
					filtered = append(filtered, child)
				}
			}
			if len(filtered) == 0 {
				deleteMappingValue(entry, "models")
			} else {
				modelsVal.Content = filtered
			}
		}
	}
	for _, entry := range joinKeyEntries(root) {
		modelsVal := findMappingValue(entry, "models")
		if modelsVal == nil || modelsVal.Kind != yaml.SequenceNode {
			continue
		}
		filtered := modelsVal.Content[:0]
		for _, child := range modelsVal.Content {
			if child.Value != modelName {
				filtered = append(filtered, child)
			}
		}
		if len(filtered) == 0 {
			// An emptied list would widen the join key to every model;
			// pause it so the operator decides.
			deleteMappingValue(entry, "models")
			setMappingValue(entry, "paused", boolNode(true))
		} else {
			modelsVal.Content = filtered
		}
	}
	if am := findMappingValue(root, "auto_mode"); am != nil && am.Kind == yaml.MappingNode {
		if v := findMappingValue(am, "model"); v != nil && v.Value == modelName {
			deleteMappingValue(root, "auto_mode")
		}
	}
	procs := findMappingValue(root, "processors")
	if procs != nil && procs.Kind == yaml.MappingNode {
		if v := findMappingValue(procs, "vision"); v != nil && v.Value == modelName {
			deleteMappingValue(procs, "vision")
		}
		if v := findMappingValue(procs, "audio"); v != nil && v.Value == modelName {
			deleteMappingValue(procs, "audio")
		}
		if v := findMappingValue(procs, "ocr"); v != nil && v.Value == modelName {
			deleteMappingValue(procs, "ocr")
		}
	}
}

// UpdateProcessors replaces the global processors block. Empty strings clear
// the corresponding field; "none" is preserved for OCR which uses it as a
// sentinel for "disable per-model fallback to vision."
func (cs *ConfigStore) UpdateProcessors(p ProcessorsConfig) error {
	cur := cs.Get()
	names := make(map[string]bool, len(cur.Models))
	for _, m := range cur.Models {
		names[m.Name] = true
	}
	if p.Vision != "" && !names[p.Vision] {
		return fmt.Errorf("vision processor references unknown model %q", p.Vision)
	}
	for _, v := range p.VisionModels {
		if !names[v] {
			return fmt.Errorf("vision cascade references unknown model %q", v)
		}
	}
	for i, e := range p.WebSearchKeys {
		if e.Provider != "tavily" && e.Provider != "brave" {
			return fmt.Errorf("web search key %d: provider must be tavily or brave", i+1)
		}
		if e.Key == "" {
			return fmt.Errorf("web search key %d: key is empty", i+1)
		}
	}
	if p.Audio != "" && p.Audio != "none" && !names[p.Audio] {
		return fmt.Errorf("audio processor references unknown model %q", p.Audio)
	}
	if p.OCR != "" && p.OCR != "none" && !names[p.OCR] {
		return fmt.Errorf("ocr processor references unknown model %q", p.OCR)
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		procs := findMappingValue(root, "processors")
		if procs == nil {
			procs = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setMappingValue(root, "processors", procs)
		}
		if procs.Kind != yaml.MappingNode {
			return fmt.Errorf("processors section is not a mapping")
		}
		writeField := func(key, val string) {
			if val == "" {
				deleteMappingValue(procs, key)
			} else {
				setMappingValue(procs, key, stringNode(val))
			}
		}
		writeField("vision", p.Vision)
		writeField("audio", p.Audio)
		writeField("ocr", p.OCR)
		writeField("web_search_key", p.WebSearchKey)
		if len(p.VisionModels) == 0 {
			deleteMappingValue(procs, "vision_models")
		} else {
			seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			for _, v := range p.VisionModels {
				seq.Content = append(seq.Content, stringNode(v))
			}
			setMappingValue(procs, "vision_models", seq)
		}
		if len(p.WebSearchKeys) == 0 {
			deleteMappingValue(procs, "web_search_keys")
		} else {
			seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			for _, e := range p.WebSearchKeys {
				m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				m.Content = append(m.Content, stringNode("provider"), stringNode(e.Provider))
				m.Content = append(m.Content, stringNode("key"), stringNode(e.Key))
				seq.Content = append(seq.Content, m)
			}
			setMappingValue(procs, "web_search_keys", seq)
		}
		return nil
	})
}

// UpdateAutoMode sets or clears the auto_mode block. An empty model removes
// it (interception off); blockProbability 0 omits the threshold (default 0.5).
func (cs *ConfigStore) UpdateAutoMode(model string, blockProbability float64) error {
	if model == "" {
		return cs.mutateYAML(func(root *yaml.Node) error {
			deleteMappingValue(root, "auto_mode")
			return nil
		})
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		node.Content = append(node.Content, stringNode("model"), stringNode(model))
		if blockProbability > 0 {
			node.Content = append(node.Content, stringNode("block_probability"), floatNode(blockProbability))
		}
		setMappingValue(root, "auto_mode", node)
		return nil
	})
}

// modelConfigNode renders a ModelConfig as a mapping node, omitting zero-valued
// fields so the resulting YAML stays clean.
func modelConfigNode(m ModelConfig) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, value *yaml.Node) {
		n.Content = append(n.Content, stringNode(key), value)
	}
	add("name", stringNode(m.Name))
	backends := m.Backends
	if len(backends) == 0 && m.Backend != "" {
		backends = []BackendConfig{{URL: m.Backend, APIKey: m.APIKey, Weight: 1}}
	}
	add("backends", backendsSeqNode(backends))
	if m.AuthHeaderName != "" {
		add("auth_header_name", stringNode(m.AuthHeaderName))
	}
	if m.AuthScheme != "" {
		add("auth_scheme", stringNode(m.AuthScheme))
	}
	if m.MetricsPath != "" {
		add("metrics_path", stringNode(m.MetricsPath))
	}
	if m.Model != "" && m.Model != m.Name {
		add("model", stringNode(m.Model))
	}
	if m.Timeout != 0 && m.Timeout != 300 {
		add("timeout", intNode(m.Timeout))
	}
	if m.Type != "" {
		add("type", stringNode(m.Type))
	}
	if m.ResponsesMode != "" {
		add("responses_mode", stringNode(m.ResponsesMode))
	}
	if m.MessagesMode != "" {
		add("messages_mode", stringNode(m.MessagesMode))
	}
	if m.NativeClassifier {
		add("native_classifier", boolNode(true))
	}
	if m.DeveloperRole != "" {
		add("developer_role", stringNode(m.DeveloperRole))
	}
	if m.ContextWindow != 0 {
		add("context_window", intNode(m.ContextWindow))
	}
	if m.SupportsVision {
		add("supports_vision", boolNode(true))
	}
	if m.SupportsAudio {
		add("supports_audio", boolNode(true))
	}
	if m.CodeLink {
		add("code_link", boolNode(true))
	}
	if m.ForcePipeline {
		add("force_pipeline", boolNode(true))
	}
	if m.RewriteVision != "" {
		add("rewrite_vision", stringNode(m.RewriteVision))
	}
	if m.RewriteDocuments != "" {
		add("rewrite_documents", stringNode(m.RewriteDocuments))
	}
	if m.RewriteWebSearch != "" {
		add("rewrite_web_search", stringNode(m.RewriteWebSearch))
	}
	if m.Region != "" {
		add("region", stringNode(m.Region))
	}
	if m.AWSAccessKey != "" {
		add("aws_access_key", stringNode(m.AWSAccessKey))
	}
	if m.AWSSecretKey != "" {
		add("aws_secret_key", stringNode(m.AWSSecretKey))
	}
	if m.AWSSessionToken != "" {
		add("aws_session_token", stringNode(m.AWSSessionToken))
	}
	if m.GuardrailID != "" {
		add("guardrail_id", stringNode(m.GuardrailID))
	}
	if m.GuardrailVersion != "" {
		add("guardrail_version", stringNode(m.GuardrailVersion))
	}
	if m.GuardrailTrace != "" {
		add("guardrail_trace", stringNode(m.GuardrailTrace))
	}
	if m.Defaults != nil && !samplingDefaultsEmpty(*m.Defaults) {
		add("defaults", samplingDefaultsNode(*m.Defaults))
	}
	if m.Processors != nil && (m.Processors.Vision != "" || m.Processors.OCR != "" || m.Processors.WebSearchKey != "") {
		add("processors", processorsNode(*m.Processors))
	}
	if len(m.ExtraBody) > 0 {
		node := &yaml.Node{}
		if err := node.Encode(m.ExtraBody); err == nil {
			add("extra_body", node)
		}
	}
	if len(m.ThinkingOff) > 0 {
		node := &yaml.Node{}
		if err := node.Encode(m.ThinkingOff); err == nil {
			add("thinking_off", node)
		}
	}
	return n
}

func backendConfigNode(b BackendConfig) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, value *yaml.Node) {
		n.Content = append(n.Content, stringNode(key), value)
	}
	add("url", stringNode(b.URL))
	if b.APIKey != "" {
		add("api_key", stringNode(b.APIKey))
	}
	if b.Weight != 0 && b.Weight != 1 {
		add("weight", intNode(b.Weight))
	}
	if b.MaxInflight != 0 {
		add("max_inflight", intNode(b.MaxInflight))
	}
	if b.Disabled {
		add("disabled", boolNode(true))
	}
	return n
}

func backendsSeqNode(backends []BackendConfig) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, b := range backends {
		n.Content = append(n.Content, backendConfigNode(b))
	}
	return n
}

func audioModelNode(a AudioModelConfig) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setMappingValue(n, "name", stringNode(a.Name))
	if a.Model != "" && a.Model != a.Name {
		setMappingValue(n, "model", stringNode(a.Model))
	}
	if a.Timeout != 0 && a.Timeout != 300 {
		setMappingValue(n, "timeout", intNode(a.Timeout))
	}
	setMappingValue(n, "backends", backendsSeqNode(a.Backends))
	return n
}

// UpdateAudioModel replaces or disables the named audio workload. Supported
// kinds are whisper and tts. A nil model removes that workload's YAML block.
func (cs *ConfigStore) UpdateAudioModel(kind string, a *AudioModelConfig) error {
	if kind != "whisper" && kind != "tts" {
		return fmt.Errorf("unknown audio workload %q", kind)
	}
	cur := cs.Get()
	var existing *AudioModelConfig
	if kind == "whisper" {
		existing = cur.Audio.Whisper
	} else {
		existing = cur.Audio.TTS
	}
	if a == nil && existing != nil {
		if refs := keyModelReferrers(cur, existing.Name); len(refs) > 0 {
			return fmt.Errorf("audio model %q is referenced by API keys: %v", existing.Name, refs)
		}
	}
	return cs.mutateYAML(func(root *yaml.Node) error {
		audio := findMappingValue(root, "audio")
		if a == nil {
			if audio != nil {
				deleteMappingValue(audio, kind)
				if len(audio.Content) == 0 {
					deleteMappingValue(root, "audio")
				}
			}
			return nil
		}
		if audio == nil {
			audio = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setMappingValue(root, "audio", audio)
		}
		if audio.Kind != yaml.MappingNode {
			return fmt.Errorf("audio section is not a mapping")
		}
		setMappingValue(audio, kind, audioModelNode(*a))
		if existing != nil && existing.Name != a.Name {
			renameKeyModelReferences(root, existing.Name, a.Name)
		}
		return nil
	})
}

func keyModelReferrers(cfg *Config, modelName string) []string {
	var refs []string
	for _, key := range cfg.Keys {
		for _, allowed := range key.Models {
			if allowed == modelName {
				refs = append(refs, key.Name)
				break
			}
		}
	}
	for _, j := range cfg.Enrollment.JoinKeys {
		for _, allowed := range j.Models {
			if allowed == modelName {
				refs = append(refs, "join key "+j.Name)
				break
			}
		}
	}
	return refs
}

// joinKeyEntries returns the enrollment.join_keys mapping nodes in root.
func joinKeyEntries(root *yaml.Node) []*yaml.Node {
	seq := findMappingValue(findMappingValue(root, "enrollment"), "join_keys")
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return nil
	}
	return seq.Content
}

// renameKeyModelReferences renames a model in API-key and join-key
// allow-lists.
func renameKeyModelReferences(root *yaml.Node, oldName, newName string) {
	var entries []*yaml.Node
	if keys := findMappingValue(root, "keys"); keys != nil && keys.Kind == yaml.SequenceNode {
		entries = keys.Content
	}
	entries = append(append([]*yaml.Node(nil), entries...), joinKeyEntries(root)...)
	for _, entry := range entries {
		models := findMappingValue(entry, "models")
		if models == nil || models.Kind != yaml.SequenceNode {
			continue
		}
		for _, name := range models.Content {
			if name.Value == oldName {
				name.Value = newName
			}
		}
	}
}

func paddleOCRNode(p PaddleOCRConfig) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setMappingValue(n, "backends", backendsSeqNode(p.Backends))
	if p.Endpoint != "" && p.Endpoint != "/layout-parsing" {
		setMappingValue(n, "endpoint", stringNode(p.Endpoint))
	}
	if p.HealthEndpoint != "" && p.HealthEndpoint != "/health" {
		setMappingValue(n, "health_endpoint", stringNode(p.HealthEndpoint))
	}
	if p.Timeout != 0 && p.Timeout != 300 {
		setMappingValue(n, "timeout", intNode(p.Timeout))
	}
	return n
}

// UpdatePaddleOCR replaces or disables the PaddleOCR document workload.
func (cs *ConfigStore) UpdatePaddleOCR(p *PaddleOCRConfig) error {
	return cs.mutateYAML(func(root *yaml.Node) error {
		docs := findMappingValue(root, "documents")
		if p == nil {
			if docs != nil {
				deleteMappingValue(docs, "paddleocr")
				if len(docs.Content) == 0 {
					deleteMappingValue(root, "documents")
				}
			}
			return nil
		}
		if docs == nil {
			docs = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setMappingValue(root, "documents", docs)
		}
		if docs.Kind != yaml.MappingNode {
			return fmt.Errorf("documents section is not a mapping")
		}
		setMappingValue(docs, "paddleocr", paddleOCRNode(*p))
		return nil
	})
}

func samplingDefaultsEmpty(d SamplingDefaults) bool {
	return d.Temperature == nil && d.TopP == nil && d.TopK == nil &&
		d.MaxNewTokens == nil && d.FrequencyPenalty == nil && d.PresencePenalty == nil &&
		d.ReasoningEffort == nil && len(d.Stop) == 0
}

func samplingDefaultsNode(d SamplingDefaults) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, value *yaml.Node) {
		n.Content = append(n.Content, stringNode(key), value)
	}
	if d.Temperature != nil {
		add("temperature", floatNode(*d.Temperature))
	}
	if d.TopP != nil {
		add("top_p", floatNode(*d.TopP))
	}
	if d.TopK != nil {
		add("top_k", intNode(*d.TopK))
	}
	if d.MaxNewTokens != nil {
		add("max_new_tokens", intNode(*d.MaxNewTokens))
	}
	if d.FrequencyPenalty != nil {
		add("frequency_penalty", floatNode(*d.FrequencyPenalty))
	}
	if d.PresencePenalty != nil {
		add("presence_penalty", floatNode(*d.PresencePenalty))
	}
	if d.ReasoningEffort != nil {
		add("reasoning_effort", stringNode(*d.ReasoningEffort))
	}
	if len(d.Stop) > 0 {
		add("stop", flowStringSeqNode(d.Stop))
	}
	return n
}

func processorsNode(p ProcessorsConfig) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, value *yaml.Node) {
		n.Content = append(n.Content, stringNode(key), value)
	}
	if p.Vision != "" {
		add("vision", stringNode(p.Vision))
	}
	if p.OCR != "" {
		add("ocr", stringNode(p.OCR))
	}
	if p.WebSearchKey != "" {
		add("web_search_key", stringNode(p.WebSearchKey))
	}
	return n
}
