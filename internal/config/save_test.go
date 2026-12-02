package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const baseFixture = `# test config
listen: ":8080"

# ── Models ────────────────────────────────────────────
models:
  - name: model-a
    backend: http://localhost:8000/v1
  - name: model-b
    backend: http://localhost:8001/v1

# ── API Keys ──────────────────────────────────────────
keys:
  - key: sk-existing-one
    name: first
    models: [model-a]
  - key: sk-existing-two
    name: second
`

func writeFixture(t *testing.T, contents string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}
	return path
}

func loadStore(t *testing.T, path string) *ConfigStore {
	t.Helper()
	cs, err := NewConfigStore(path)
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	return cs
}

func TestKeyHashStableAcrossCalls(t *testing.T) {
	h1 := KeyHash("sk-hello")
	h2 := KeyHash("sk-hello")
	if h1 != h2 {
		t.Fatalf("KeyHash not stable: %q vs %q", h1, h2)
	}
	if KeyHash("sk-hello") == KeyHash("sk-world") {
		t.Fatal("KeyHash collision on distinct inputs")
	}
	if len(h1) != 16 {
		t.Fatalf("KeyHash should be 16 hex chars, got %d", len(h1))
	}
}

func TestMaskKey(t *testing.T) {
	cases := map[string]string{
		"dy-3855abcdef0123456789":  "dy-3855...89",
		"sk-abcdef":                "***", // too short
		"":                         "***",
		"dy-abcdefghijklmnopqrstu": "dy-abcd...tu",
	}
	for in, want := range cases {
		got := MaskKey(in)
		if got != want {
			t.Errorf("MaskKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGenerateKeyFormat(t *testing.T) {
	k, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if !strings.HasPrefix(k, "dy-") {
		t.Errorf("expected dy- prefix, got %q", k)
	}
	if len(k) != 3+48 { // dy- + 24 bytes × 2 hex chars
		t.Errorf("unexpected key length %d", len(k))
	}
}

func TestAddKeyAppendsAndReturnsFullKey(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)

	before := len(cs.Get().Keys)
	key, err := cs.AddKey("derek-laptop")
	if err != nil {
		t.Fatalf("AddKey: %v", err)
	}
	if !strings.HasPrefix(key, "dy-") {
		t.Errorf("generated key should start with dy-, got %q", key)
	}
	after := cs.Get().Keys
	if len(after) != before+1 {
		t.Fatalf("expected %d keys after add, got %d", before+1, len(after))
	}
	last := after[len(after)-1]
	if last.Name != "derek-laptop" || last.Key != key {
		t.Errorf("appended key mismatch: got %+v", last)
	}
}

func TestAddKeyRejectsEmptyName(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if _, err := cs.AddKey(""); err == nil {
		t.Fatal("expected error for empty name")
	}
}

func TestAddKeyPreservesComments(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if _, err := cs.AddKey("newbie"); err != nil {
		t.Fatalf("AddKey: %v", err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading config: %v", err)
	}
	text := string(out)
	for _, marker := range []string{"# test config", "# ── Models ", "# ── API Keys "} {
		if !strings.Contains(text, marker) {
			t.Errorf("comment %q missing after save\n--- file ---\n%s", marker, text)
		}
	}
}

func TestUpdateKeyModelsReplacesList(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)

	target := cs.Get().Keys[0]
	hash := KeyHash(target.Key)
	if err := cs.UpdateKeyModels(hash, []string{"model-b"}); err != nil {
		t.Fatalf("UpdateKeyModels: %v", err)
	}
	got := cs.Get().Keys[0]
	if len(got.Models) != 1 || got.Models[0] != "model-b" {
		t.Errorf("expected [model-b], got %v", got.Models)
	}
}

func TestUpdateKeyModelsEmptyClearsRestriction(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)

	target := cs.Get().Keys[0]
	hash := KeyHash(target.Key)
	if err := cs.UpdateKeyModels(hash, nil); err != nil {
		t.Fatalf("UpdateKeyModels: %v", err)
	}
	got := cs.Get().Keys[0]
	if len(got.Models) != 0 {
		t.Errorf("expected empty models after clear, got %v", got.Models)
	}
}

func TestUpdateKeyModelsRejectsUnknownModel(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	hash := KeyHash(cs.Get().Keys[0].Key)
	if err := cs.UpdateKeyModels(hash, []string{"nonexistent"}); err == nil {
		t.Fatal("expected error for unknown model")
	}
}

func TestUpdateKeyMaxConcurrent(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	hash := KeyHash(cs.Get().Keys[0].Key)

	if err := cs.UpdateKeyMaxConcurrent(hash, 3); err != nil {
		t.Fatalf("UpdateKeyMaxConcurrent: %v", err)
	}
	if got := cs.Get().Keys[0].MaxConcurrent; got != 3 {
		t.Fatalf("max_concurrent = %d, want 3", got)
	}

	// Rotating the secret keeps the limit.
	newKey, err := cs.RotateKey(hash)
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if got := cs.Get().Keys[0].MaxConcurrent; got != 3 {
		t.Fatalf("max_concurrent after rotate = %d, want 3", got)
	}
	hash = KeyHash(newKey)

	if err := cs.UpdateKeyMaxConcurrent(hash, 0); err != nil {
		t.Fatalf("clear limit: %v", err)
	}
	if got := cs.Get().Keys[0].MaxConcurrent; got != 0 {
		t.Fatalf("max_concurrent after clear = %d, want 0", got)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "max_concurrent") {
		t.Errorf("cleared limit left max_concurrent in the file:\n%s", raw)
	}

	for _, bad := range []int{-1, MaxKeyConcurrentCeiling + 1} {
		if err := cs.UpdateKeyMaxConcurrent(hash, bad); err == nil {
			t.Errorf("limit %d accepted", bad)
		}
	}
}

func TestRenameKey(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	hash := KeyHash(cs.Get().Keys[0].Key)
	if err := cs.RenameKey(hash, "first-renamed"); err != nil {
		t.Fatalf("RenameKey: %v", err)
	}
	if cs.Get().Keys[0].Name != "first-renamed" {
		t.Errorf("rename did not take: got %q", cs.Get().Keys[0].Name)
	}
}

func TestDeleteKeyRemovesEntry(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	hash := KeyHash(cs.Get().Keys[1].Key) // delete the "second" key
	if err := cs.DeleteKey(hash); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	keys := cs.Get().Keys
	if len(keys) != 1 || keys[0].Name != "first" {
		t.Errorf("unexpected keys after delete: %+v", keys)
	}
}

func TestDeleteKeyRefusesLastRemaining(t *testing.T) {
	fixture := `listen: ":8080"
models:
  - name: model-a
    backend: http://localhost:8000/v1
keys:
  - key: sk-only
    name: only
`
	path := writeFixture(t, fixture)
	cs := loadStore(t, path)
	hash := KeyHash("sk-only")
	if err := cs.DeleteKey(hash); err == nil {
		t.Fatal("expected error when deleting last key")
	}
}

func TestAddModelRoundTrip(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	newModel := ModelConfig{
		Name:           "model-c",
		Backend:        "http://localhost:8002/v1",
		Type:           BackendOpenAI,
		ContextWindow:  32000,
		SupportsVision: true,
	}
	if err := cs.AddModel(newModel); err != nil {
		t.Fatalf("AddModel: %v", err)
	}
	got := FindModel(cs.Get(), "model-c")
	if got == nil {
		t.Fatal("model-c not found after add")
	}
	if got.Backend != newModel.Backend || got.ContextWindow != 32000 || !got.SupportsVision {
		t.Errorf("round-trip mismatch: %+v", got)
	}
}

func TestAliasMutatorsRoundTrip(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	backupPath := path + legacyConfigBackupSuffix
	backupBefore, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("reading migration backup: %v", err)
	}
	if err := cs.AddAlias("reviewer-model", "model-b"); err != nil {
		t.Fatalf("AddAlias: %v", err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("stat saved config: %v", err)
	} else if got := info.Mode().Perm(); got != 0o660 {
		t.Fatalf("saved config mode = %04o, want 0660", got)
	}
	if got := cs.Get().Aliases["reviewer-model"]; got != "model-b" {
		t.Fatalf("in-memory alias target = %q", got)
	}

	reloaded := loadStore(t, path)
	if got := reloaded.Get().Aliases["reviewer-model"]; got != "model-b" {
		t.Fatalf("reloaded alias target = %q", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "aliases:\n  reviewer-model: model-b") {
		t.Fatalf("alias mapping missing from YAML:\n%s", data)
	}
	if !strings.Contains(string(data), "# test config") {
		t.Fatal("alias mutation did not preserve YAML comments")
	}
	if err := reloaded.UpdateAlias("reviewer-model", "model-a"); err != nil {
		t.Fatalf("UpdateAlias: %v", err)
	}
	if got := reloaded.Get().Aliases["reviewer-model"]; got != "model-a" {
		t.Fatalf("updated alias target = %q", got)
	}
	backupAfter, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("reading migration backup after mutation: %v", err)
	}
	if string(backupAfter) != string(backupBefore) {
		t.Fatal("alias mutation changed the migration backup")
	}

	if err := reloaded.DeleteAlias("reviewer-model"); err != nil {
		t.Fatalf("DeleteAlias: %v", err)
	}
	if _, ok := reloaded.Get().Aliases["reviewer-model"]; ok {
		t.Fatal("alias remains after delete")
	}
}

func TestAddAliasRejectsInvalidCurrentConfigReferences(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if err := cs.AddAlias("model-a", "model-b"); err == nil {
		t.Fatal("expected model-name collision to fail")
	}
	if err := cs.AddAlias("reviewer", "missing"); err == nil {
		t.Fatal("expected missing target to fail")
	}
	if err := cs.AddAlias("fast", "model-b"); err != nil {
		t.Fatal(err)
	}
	if err := cs.AddAlias("reviewer", "fast"); err == nil {
		t.Fatal("expected alias chain to fail")
	}
}

func TestAddModelDuplicateRejected(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	err := cs.AddModel(ModelConfig{Name: "model-a", Backend: "http://localhost:1/v1"})
	if err == nil {
		t.Fatal("expected duplicate name error")
	}
}

func TestUpdateModelSupportsRename(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	err := cs.UpdateModel("model-a", ModelConfig{
		Name:    "model-a-renamed",
		Backend: "http://localhost:8000/v1",
	})
	if err != nil {
		t.Fatalf("UpdateModel rename: %v", err)
	}
	if FindModel(cs.Get(), "model-a-renamed") == nil {
		t.Error("renamed model not found")
	}
	if FindModel(cs.Get(), "model-a") != nil {
		t.Error("original name should be gone")
	}
	if got := cs.Get().Keys[0].Models; len(got) != 1 || got[0] != "model-a-renamed" {
		t.Fatalf("key model reference was not renamed: %v", got)
	}
}

func TestDeleteModelRefusesWhenReferenced(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	// model-a is in keys[0].models, so non-force delete should fail.
	err := cs.DeleteModel("model-a", false)
	if err == nil {
		t.Fatal("expected error for referenced model")
	}
	if !strings.Contains(err.Error(), "referenced") {
		t.Errorf("expected 'referenced' in error, got %v", err)
	}
}

func TestDeleteModelForceStripsReferences(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if err := cs.DeleteModel("model-a", true); err != nil {
		t.Fatalf("DeleteModel force: %v", err)
	}
	// model-a gone, and keys[0].Models should no longer contain it.
	if FindModel(cs.Get(), "model-a") != nil {
		t.Error("model-a still present after force delete")
	}
	for _, k := range cs.Get().Keys {
		for _, m := range k.Models {
			if m == "model-a" {
				t.Errorf("key %q still references deleted model-a", k.Name)
			}
		}
	}
}

func TestDeleteModelWhenUnreferenced(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if err := cs.DeleteModel("model-b", false); err != nil {
		t.Fatalf("DeleteModel: %v", err)
	}
	if FindModel(cs.Get(), "model-b") != nil {
		t.Error("model-b should be gone")
	}
}

func TestLookupKeyByHashUnknown(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if err := cs.UpdateKeyModels("deadbeef", []string{"model-a"}); err == nil {
		t.Fatal("expected error for unknown hash")
	}
}

func TestRotateKeyPreservesNameAndModels(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)

	newKey, err := cs.RotateKey(KeyHash("sk-existing-one"))
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if newKey == "sk-existing-one" || !strings.HasPrefix(newKey, "dy-") {
		t.Fatalf("unexpected new key %q", newKey)
	}

	cfg := cs.Get()
	if LookupKeyByHash(cfg, KeyHash("sk-existing-one")) != "" {
		t.Error("old key still present after rotation")
	}
	found := false
	for _, k := range cfg.Keys {
		if k.Key == newKey {
			found = true
			if k.Name != "first" {
				t.Errorf("rotation lost name: %q", k.Name)
			}
			if len(k.Models) != 1 || k.Models[0] != "model-a" {
				t.Errorf("rotation lost model allowlist: %v", k.Models)
			}
		}
	}
	if !found {
		t.Fatal("new key not present in config")
	}
}

func TestRotateKeyUnknownHash(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cs := loadStore(t, path)
	if _, err := cs.RotateKey("deadbeefdeadbeef"); err == nil {
		t.Fatal("expected error for unknown key hash")
	}
}

func TestLookupKeyByHash(t *testing.T) {
	path := writeFixture(t, baseFixture)
	cfg := loadStore(t, path).Get()
	if got := LookupKeyByHash(cfg, KeyHash("sk-existing-two")); got != "sk-existing-two" {
		t.Errorf("lookup returned %q", got)
	}
	if got := LookupKeyByHash(cfg, "nope"); got != "" {
		t.Errorf("expected empty for unknown hash, got %q", got)
	}
}

func TestThinkingOffSurvivesUpdateModel(t *testing.T) {
	fixture := `models:
  - name: m
    backend: http://localhost:8000/v1
    rewrite_documents: "on"
    thinking_off:
      chat_template_kwargs:
        enable_thinking: false
`
	cs := loadStore(t, writeFixture(t, fixture))
	m := FindModel(cs.Get(), "m")
	kw, _ := m.ThinkingOff["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != false {
		t.Fatalf("thinking_off not parsed: %#v", m.ThinkingOff)
	}
	// Simulate the admin form: no ThinkingOff in the payload.
	upd := *m
	upd.ThinkingOff = nil
	if err := cs.UpdateModel("m", upd); err != nil {
		t.Fatalf("UpdateModel: %v", err)
	}
	m = FindModel(cs.Get(), "m")
	kw, _ = m.ThinkingOff["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != false {
		t.Fatalf("thinking_off lost on update: %#v", m.ThinkingOff)
	}
	if m.RewriteDocuments != "on" {
		t.Fatalf("rewrite_documents lost on update: %q", m.RewriteDocuments)
	}
}

func TestAuthHeaderRoundTrip(t *testing.T) {
	fixture := `models:
  - name: litellm
    backends:
      - url: http://localhost:4000/v1
        api_key: sk-litellm
    auth_header_name: x-litellm-api-key
    auth_scheme: raw
`
	cs := loadStore(t, writeFixture(t, fixture))
	m := FindModel(cs.Get(), "litellm")
	if m.AuthHeaderName != "x-litellm-api-key" || m.AuthScheme != AuthSchemeRaw {
		t.Fatalf("parsed auth fields = (%q, %q)", m.AuthHeaderName, m.AuthScheme)
	}
	upd := *m
	upd.Timeout = 120
	if err := cs.UpdateModel("litellm", upd); err != nil {
		t.Fatalf("UpdateModel: %v", err)
	}
	m2 := FindModel(cs.Get(), "litellm")
	if m2.AuthHeaderName != "x-litellm-api-key" || m2.AuthScheme != AuthSchemeRaw {
		t.Fatalf("auth fields lost after UpdateModel: (%q, %q)", m2.AuthHeaderName, m2.AuthScheme)
	}
}

func TestExtraBodySurvivesUpdateModel(t *testing.T) {
	fixture := `models:
  - name: glm
    backends:
      - url: http://localhost:8000/v1
    extra_body:
      chat_template_kwargs:
        enable_thinking: true
`
	cs := loadStore(t, writeFixture(t, fixture))
	m := FindModel(cs.Get(), "glm")
	kw, _ := m.ExtraBody["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != true {
		t.Fatalf("extra_body not parsed: %#v", m.ExtraBody)
	}
	upd := *m
	upd.ExtraBody = nil
	if err := cs.UpdateModel("glm", upd); err != nil {
		t.Fatalf("UpdateModel: %v", err)
	}
	m2 := FindModel(cs.Get(), "glm")
	kw, _ = m2.ExtraBody["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != true {
		t.Fatalf("extra_body lost on update: %#v", m2.ExtraBody)
	}
}
