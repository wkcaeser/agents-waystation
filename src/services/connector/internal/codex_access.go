package internal

import (
	"errors"
	"strings"

	"github.com/google/uuid"
)

const codexWriterConflict = "codex_writer_conflict"

// Match only this session's writer conflict, and only while opening a thread
// (or in exec's stderr if exec could not start a turn).
func codexWriterConflictError(nativeID, details string) error {
	if nativeID == "" || !strings.Contains(strings.ToLower(details), "thread "+strings.ToLower(nativeID)+" already has an active writer") {
		return nil
	}
	return &commandError{Code: codexWriterConflict, Err: errors.New("this Codex session is occupied by another writer")}
}

func (r *Runtime) probeCodexSessionAccess(session *ParsedSession) (sessionAccessResult, externalSessionOwner) {
	threadID, err := uuid.Parse(session.NativeSessionID)
	if err != nil || threadID.String() != session.NativeSessionID {
		return sessionAccessResult{Status: "unsupported"}, nil
	}
	result, external := probeCodexWriter(r.cfg.CodexHome, session.NativeSessionID)
	if result.Status == "occupied" {
		result.Owner = "external"
	}
	if external == (codexExternalWriter{}) {
		return result, nil
	}
	return result, codexAccessOwner{external}
}

type codexAccessOwner struct{ writer codexExternalWriter }

func (o codexAccessOwner) same(other externalSessionOwner) bool {
	otherOwner, ok := other.(codexAccessOwner)
	return ok && o.writer == otherOwner.writer
}

func (o codexAccessOwner) release() error { return releaseCodexWriter(o.writer) }
