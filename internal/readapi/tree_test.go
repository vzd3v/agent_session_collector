package readapi

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/vzd3v/agent_session_collector/internal/artifact"
	"github.com/vzd3v/agent_session_collector/internal/nativeid"
	"github.com/vzd3v/agent_session_collector/sessionapi"
)

func TestCodexArchiveIncludesCompleteTreeFromAnyAnchor(t *testing.T) {
	const limit = 128
	f := newLimitedFixture(t, limit)
	root := f.addCodex(t, f.first, 1, "")
	child := f.addCodex(t, f.first, 2, spawnFrom(codexID(1)))
	want := map[string]string{root.ArtifactID: root.SHA256, child.ArtifactID: child.SHA256}
	for i := 3; i <= 70; i++ {
		ref := f.addCodex(t, f.first, i, spawnFrom(codexID(i-1)))
		want[ref.ArtifactID] = ref.SHA256
	}
	f.addCodex(t, f.first, 71, fmt.Sprintf(`,"parent_thread_id":%q,"forked_from_id":%q`, codexID(1), codexID(1)))
	f.addCodex(t, f.second, 72, spawnFrom(codexID(1)))
	f.addCodex(t, f.first, 73, fmt.Sprintf(`,"session_id":%q`, codexID(1)))

	response, err := f.client.Open(t.Context(), child, sessionapi.Transcript, "")
	if response != nil {
		_ = response.Body.Close()
	}
	requireStatus(t, err, http.StatusRequestEntityTooLarge)
	for _, selected := range []sessionapi.Ref{root, child} {
		metadata, contents := downloadBundle(t, f.client, selected)
		if metadata.Anchor != selected || len(metadata.Artifacts) != len(want) || len(contents) != len(want) {
			t.Fatalf("incomplete tree for %s: manifest=%d contents=%d", selected.ArtifactID, len(metadata.Artifacts), len(contents))
		}
		for _, member := range metadata.Artifacts {
			if want[member.ArtifactID] != member.SHA256 || contents[member.ArtifactID+".jsonl"] != member.SHA256 {
				t.Fatalf("unexpected member %s", member.ArtifactID)
			}
		}
	}
	if _, err := f.db.Exec("UPDATE sessions SET projection_version=1 WHERE artifact_id=?", child.ArtifactID); err != nil {
		t.Fatal(err)
	}
	response, err = f.client.Open(t.Context(), root, sessionapi.Archive, "")
	if response != nil {
		_ = response.Body.Close()
	}
	requireStatus(t, err, http.StatusServiceUnavailable)
}

func TestArchiveRejectsMissingParentAndCapture(t *testing.T) {
	f := newFixture(t)
	child := f.addCodex(t, f.first, 2, spawnFrom(codexID(1)))
	response, err := f.client.Open(t.Context(), child, sessionapi.Archive, "")
	if response != nil {
		_ = response.Body.Close()
	}
	requireStatus(t, err, http.StatusConflict)
	unlinked := f.addCodex(t, f.first, 3, `,"thread_source":"subagent"`)
	response, err = f.client.Open(t.Context(), unlinked, sessionapi.Archive, "")
	if response != nil {
		_ = response.Body.Close()
	}
	requireStatus(t, err, http.StatusConflict)

	root := f.addCodex(t, f.first, 1, "")
	var path string
	if err := f.db.QueryRow("SELECT mirror_path FROM sessions WHERE artifact_id=?", child.ArtifactID).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	response, err = f.client.Open(t.Context(), root, sessionapi.Archive, "")
	if response != nil {
		_ = response.Body.Close()
	}
	requireStatus(t, err, http.StatusConflict)
}

func TestArchiveDoesNotCompleteAfterInPlaceMutation(t *testing.T) {
	f := newFixture(t)
	ref, filename := f.add(t, f.first, testRootRecord, artifact.Transcript, testTranscript)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.server.Config.Handler.ServeHTTP(&rewriteOnFirstWrite{ResponseWriter: w, filename: filename}, r)
	}))
	t.Cleanup(server.Close)
	client, err := sessionapi.NewClient(server.URL, testToken, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Open(t.Context(), ref, sessionapi.Archive, "")
	if err == nil {
		_, err = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("archive transfer completed after capture changed")
	}
	written, err := os.ReadFile(filename)
	if err != nil || string(written) != strings.Repeat("x", len(testTranscript)) {
		t.Fatalf("capture was never mutated after preflight: %v", err)
	}
}

type rewriteOnFirstWrite struct {
	http.ResponseWriter
	filename string
}

func (w *rewriteOnFirstWrite) Write(body []byte) (int, error) {
	if w.filename != "" {
		err := os.WriteFile(w.filename, []byte(strings.Repeat("x", len(testTranscript))), 0o600)
		w.filename = ""
		if err != nil {
			return 0, err
		}
	}
	return w.ResponseWriter.Write(body)
}

func codexID(n int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
}

func spawnFrom(parent string) string {
	return fmt.Sprintf(`,"source":{"subagent":{"thread_spawn":{"parent_thread_id":%q}}}`, parent)
}

func (f fixture) addCodex(t *testing.T, src string, number int, extras string) sessionapi.Ref {
	t.Helper()
	id := codexID(number)
	path := "sessions/rollout-2026-01-01T00-00-00-" + id + ".jsonl"
	body := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q%s}}\n", id, extras)
	p := nativeid.Parse(strings.NewReader(body), "codex", path, artifact.Transcript)
	ref, _ := f.add(t, src, path, artifact.Transcript, body)
	evidence, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.db.Exec(`UPDATE sessions SET agent='codex',native_session_id=?,native_root_id=?,native_parent_id=?,
native_fork_id=?,native_subagent_parent_id=?,projection_version=?,identity_evidence_json=? WHERE artifact_id=?`,
		p.SessionID, p.RootID, p.ParentID, p.ForkID, p.SubagentParentID, nativeid.Version, string(evidence), ref.ArtifactID)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func downloadBundle(t *testing.T, client *sessionapi.Client, ref sessionapi.Ref) (manifest, map[string]string) {
	t.Helper()
	response, err := client.Open(t.Context(), ref, sessionapi.Archive, "")
	if err != nil {
		t.Fatal(err)
	}
	body := gzipBody(t, response.Body)
	reader := tar.NewReader(body)
	first, err := reader.Next()
	if err != nil || first.Name != "manifest.json" {
		t.Fatalf("manifest header=%v error=%v", first, err)
	}
	var metadata manifest
	if err := json.NewDecoder(reader).Decode(&metadata); err != nil {
		t.Fatal(err)
	}
	contents := make(map[string]string)
	for {
		entry, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		capture, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		contents[entry.Name] = digest(string(capture))
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		t.Fatalf("gzip footer: %v", err)
	}
	return metadata, contents
}
