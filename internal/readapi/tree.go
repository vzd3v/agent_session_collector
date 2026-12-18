package readapi

import (
	"cmp"
	"context"
	"database/sql"
	"path"
	"strings"

	"github.com/vzd3v/agent_session_collector/internal/nativeid"
)

func (s *Server) members(ctx context.Context, first row) ([]row, error) {
	var members []row
	var err error
	switch first.Provider {
	case "claude":
		members, err = s.claudeMembers(ctx, first)
	case "codex":
		members, err = s.codexMembers(ctx, first)
	default:
		if first.NativeID == "" {
			return nil, errTree
		}
		members = []row{first}
	}
	if err != nil {
		return nil, err
	}
	for _, member := range members {
		if member.ArtifactID == first.ArtifactID && member.SHA256 == first.SHA256 {
			return members, nil
		}
	}
	return nil, errGeneration
}

func (s *Server) claudeMembers(ctx context.Context, first row) ([]row, error) {
	id := cmp.Or(first.RootID, first.NativeID)
	if id == "" {
		return nil, errTree
	}
	project, _ := claudeProject(first.relativePath, id)
	rows, err := s.db.QueryContext(ctx, "SELECT "+fields+storage+" FROM sessions WHERE "+visible+
		" AND source_id=? AND agent='claude' AND "+groupID+"=? ORDER BY artifact_id", first.SourceID, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var members []row
	rootFound := false
	for rows.Next() {
		member, err := scan(rows, true)
		if err != nil {
			return nil, err
		}
		memberProject, child := claudeProject(member.relativePath, id)
		if memberProject == project {
			members = append(members, member)
			rootFound = rootFound || !child
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !rootFound {
		return nil, errTree
	}
	return members, nil
}

func claudeProject(relativePath, nativeID string) (string, bool) {
	project, _, child := strings.Cut(relativePath, "/"+nativeID+"/subagents/")
	if child {
		return project, true
	}
	return path.Dir(relativePath), false
}

func (s *Server) codexMembers(ctx context.Context, first row) ([]row, error) {
	if first.NativeID == "" {
		return nil, errTree
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var stale bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE "+visible+
		" AND source_id=? AND agent='codex' AND projection_version<?)", first.SourceID, nativeid.Version).Scan(&stale)
	if err != nil {
		return nil, err
	}
	if stale {
		return nil, errReindex
	}
	root, err := codexRoot(ctx, tx, first)
	if err != nil {
		return nil, err
	}
	// UNION visits each native ID once, even when there are multiple captures of the same thread.
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE tree(id) AS (
  SELECT ?
  UNION
  SELECT native_session_id FROM sessions JOIN tree ON native_subagent_parent_id=tree.id
  WHERE `+visible+` AND source_id=? AND agent='codex' AND native_session_id<>''
)
SELECT `+fields+storage+` FROM sessions WHERE `+visible+`
AND source_id=? AND agent='codex' AND native_session_id IN (SELECT id FROM tree) ORDER BY artifact_id`,
		root, first.SourceID, first.SourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanCodexMembers(rows, root)
}

func codexRoot(ctx context.Context, tx *sql.Tx, first row) (string, error) {
	visited := map[string]bool{}
	for id := first.NativeID; ; {
		if visited[id] {
			return "", errTree
		}
		visited[id] = true
		var count int
		var incomplete int
		var parent sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT native_subagent_parent_id),min(native_subagent_parent_id),
count(CASE WHEN json_extract(identity_evidence_json,'$.status')=? THEN 1 END) FROM sessions WHERE `+
			visible+" AND source_id=? AND agent='codex' AND native_session_id=?",
			nativeid.UnknownSubagentParent, first.SourceID, id).Scan(&count, &parent, &incomplete)
		if err != nil {
			return "", err
		}
		if count != 1 || !parent.Valid || incomplete != 0 {
			return "", errTree
		}
		if parent.String == "" {
			return id, nil
		}
		id = parent.String
	}
}

func scanCodexMembers(rows *sql.Rows, root string) ([]row, error) {
	parents := map[string]string{}
	var members []row
	for rows.Next() {
		member, err := scan(rows, true)
		if err != nil {
			return nil, err
		}
		parent, seen := parents[member.NativeID]
		if (seen && parent != member.subagentParent) || (member.NativeID == root) != (member.subagentParent == "") {
			return nil, errTree
		}
		parents[member.NativeID] = member.subagentParent
		members = append(members, member)
	}
	return members, rows.Err()
}
