package remote

import (
	"errors"
	"mime"
	"net/http"
	"path"
	"strconv"
	"time"

	"debbie/internal/tools"
)

func (s *Server) file(w http.ResponseWriter, r *http.Request, g *grant) {
	if s.files == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	snapshot, _ := s.feed.latest()
	files := snapshot.Scope
	if files == nil || snapshot.Session == 0 || q.Get("session") != strconv.FormatUint(snapshot.Session, 10) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	// Recheck after reading or decoding. A session switch or a lock can
	// happen while an expensive image is being prepared.
	stillCurrent := func() bool {
		if s.access.check(g.token, false) == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		if current, _ := s.feed.latest(); current.Session != snapshot.Session {
			w.WriteHeader(http.StatusConflict)
			return false
		}
		return true
	}
	name := q.Get("path")
	folders := r.URL.Path == "/api/folders"
	if r.URL.Path == "/api/files" || folders {
		list := files.List
		if folders {
			list = s.files.Folders
		}
		res, err := list(r.Context(), name, q.Get("q"))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !stillCurrent() {
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	var data []byte
	var media string
	var err error
	if r.URL.Path == "/api/thumb" && q.Get("cover") == "1" {
		data, media, err = files.Cover(name)
	} else {
		data, media, err = files.Read(name, r.URL.Path == "/api/thumb")
	}
	if err != nil {
		code := http.StatusNotFound
		if errors.Is(err, tools.ErrSharedSize) {
			code = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(code)
		return
	}
	if !stillCurrent() {
		return
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	// With the size known, a file cut short is an error in the browser.
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	send(w, data, g.done)
}

// send writes a file piece by piece. A slow line takes the time it needs,
// as long as something gets through; a lock ends it.
func send(w http.ResponseWriter, data []byte, revoked <-chan struct{}) {
	rc := http.NewResponseController(w)
	for len(data) > 0 {
		select {
		case <-revoked:
			return
		default:
		}
		n := min(len(data), 64<<10)
		rc.SetWriteDeadline(time.Now().Add(20 * time.Second))
		if _, err := w.Write(data[:n]); err != nil {
			return
		}
		data = data[n:]
	}
}
