package readapi

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/vzd3v/agent_session_collector/sessionapi"
)

var (
	errPageComplete  = errors.New("event page ready")
	errInvalidRecord = errors.New("transcript contains an invalid JSON record")
)

func (s *Server) events(w http.ResponseWriter, r *http.Request, p row, values url.Values) {
	limit := pageLimit(values.Get("limit"), 40, 100)
	scope := sessionapi.Ref{SourceID: p.SourceID, ArtifactID: p.ArtifactID}
	pos := eventPosition{SHA256: p.SHA256}
	if limit == 0 {
		http.Error(w, "invalid limit", http.StatusBadRequest)
		return
	}
	if err := s.parseCursor(values.Get("cursor"), scope, &pos); err != nil {
		s.respondError(w, err)
		return
	}
	if pos.SHA256 != p.SHA256 || pos.Offset < 0 || pos.Offset > p.SizeBytes {
		s.respondError(w, errGeneration)
		return
	}
	file, err := s.openCapture(r.Context(), p)
	if err != nil {
		s.respondError(w, err)
		return
	}
	defer func() { _ = file.file.Close() }()
	page := sessionapi.Events{Ref: p.Ref, Records: []json.RawMessage{}}
	err = file.read(r.Context(), pos.Offset, func(reader io.Reader) error {
		return readEvents(reader, &page, &pos, p.SizeBytes, limit)
	})
	if errors.Is(err, errPageComplete) {
		page.NextCursor = s.signCursor(scope, pos)
	} else if err != nil {
		s.respondError(w, err)
		return
	}
	s.respondJSON(w, r, page)
}

func readEvents(reader io.Reader, page *sessionapi.Events, pos *eventPosition, size int64, limit int) error {
	const maxPageBytes = 1 << 20
	input := bufio.NewReaderSize(reader, maxPageBytes)
	total := 0
	for {
		line, err := input.ReadSlice('\n')
		eof := errors.Is(err, io.EOF)
		if errors.Is(err, bufio.ErrBufferFull) {
			return errLimit
		}
		if err != nil && !eof {
			return err
		}
		raw := bytes.TrimSpace(line)
		if len(raw) != 0 {
			if !json.Valid(raw) {
				if !eof {
					return errInvalidRecord
				}
				page.IncompleteTail = true
			} else {
				if total+len(raw) > maxPageBytes {
					return errPageComplete
				}
				page.Records = append(page.Records, bytes.Clone(raw))
				total += len(raw)
			}
		}
		pos.Offset += int64(len(line))
		if pos.Offset > size || (eof && pos.Offset != size) {
			return errGeneration
		}
		if eof {
			return nil
		}
		if len(page.Records) == limit && pos.Offset < size {
			return errPageComplete
		}
	}
}

func (s *Server) transcript(w http.ResponseWriter, r *http.Request, p row, _ url.Values) {
	file, err := s.openCapture(r.Context(), p)
	if err != nil {
		s.respondError(w, err)
		return
	}
	defer func() { _ = file.file.Close() }()
	w.Header().Set("X-Content-SHA256", p.SHA256)
	s.writeEncoded(w, r, "application/x-ndjson", func(dst io.Writer) error {
		return file.write(r.Context(), dst)
	})
}

type manifest struct {
	Version   int                  `json:"version"`
	Anchor    sessionapi.Ref       `json:"anchor"`
	Artifacts []sessionapi.Session `json:"artifacts"`
}

func (s *Server) bundle(w http.ResponseWriter, r *http.Request, p row, _ url.Values) {
	controller := http.NewResponseController(w)
	err := controller.SetWriteDeadline(time.Time{})
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.respondError(w, err)
		return
	}
	members, err := s.members(r.Context(), p)
	if err != nil {
		s.respondError(w, err)
		return
	}
	header := manifest{Version: 1, Anchor: p.Ref, Artifacts: make([]sessionapi.Session, 0, len(members))}
	for _, member := range members {
		file, err := s.findCapture(r.Context(), member, 0, false)
		if err != nil {
			s.respondError(w, err)
			return
		}
		header.Artifacts = append(header.Artifacts, member.Session)
		if err := file.file.Close(); err != nil {
			s.respondError(w, err)
			return
		}
	}
	body, err := json.Marshal(header)
	if err != nil {
		s.respondError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote("session-"+p.ArtifactID+".tar.gz"))
	stream := io.Writer(w)
	archive := archiveWriter{w, controller, s.timeout}
	if s.timeout > 0 {
		stream = archive
	}
	z, err := gzip.NewWriterLevel(stream, gzip.BestSpeed)
	if err != nil {
		s.respondError(w, err)
		return
	}
	t := tar.NewWriter(z)
	if err = writeEntry(t, "manifest.json", int64(len(body))); err == nil {
		_, err = t.Write(body)
	}
	if err != nil {
		s.abort(err)
	}
	if err := z.Flush(); err != nil {
		s.abort(err)
	}
	if err := archive.flush(); err != nil {
		s.abort(err)
	}
	for _, member := range members {
		if err := s.writeMember(r.Context(), t, member); err != nil {
			s.abort(err)
		}
	}
	if err := t.Close(); err != nil {
		s.abort(err)
	}
	if err := z.Close(); err != nil {
		s.abort(err)
	}
	if err := archive.flush(); err != nil {
		s.abort(err)
	}
}

// Bound stalled writes without imposing an absolute deadline on a streaming archive.
type archiveWriter struct {
	io.Writer
	controller *http.ResponseController
	timeout    time.Duration
}

func (w archiveWriter) Write(p []byte) (int, error) {
	err := w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	if errors.Is(err, http.ErrNotSupported) {
		return w.Writer.Write(p)
	}
	if err != nil {
		return 0, err
	}
	n, err := w.Writer.Write(p)
	return n, errors.Join(err, w.controller.SetWriteDeadline(time.Time{}))
}

func (w archiveWriter) flush() error {
	if w.timeout <= 0 {
		err := w.controller.Flush()
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	err := w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(w.controller.Flush(), w.controller.SetWriteDeadline(time.Time{}))
}

func (s *Server) writeMember(ctx context.Context, writer *tar.Writer, member row) error {
	file, err := s.findCapture(ctx, member, 0, true)
	if err != nil {
		return err
	}
	defer func() { _ = file.file.Close() }()
	if err := writeEntry(writer, member.ArtifactID+".jsonl", member.SizeBytes); err != nil {
		return err
	}
	return file.write(ctx, writer)
}

func writeEntry(t *tar.Writer, name string, size int64) error {
	return t.WriteHeader(&tar.Header{Name: name, Size: size, Mode: 0o600})
}
