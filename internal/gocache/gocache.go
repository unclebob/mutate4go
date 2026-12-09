// Package gocache implements a GOCACHEPROG server that layers a throwaway
// directory over the regular go build cache: reads fall through to the
// regular cache, writes stay in the layer.
//
// Mutation runs compile objects nobody will ask for again (each mutant's
// package, and every dependent whose export data the mutant changed). The go
// command only trims cache entries unused for five days, so a night of
// mutation used to leave tens of gigabytes behind. With the layer, those
// writes disappear with the run while dependencies stay warm.
package gocache

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Arg is the hidden first argument that turns the mutate4go binary into the
// cache server.
const Arg = "__gocacheprog"

type request struct {
	ID       int64
	Command  string
	ActionID []byte `json:",omitempty"`
	OutputID []byte `json:",omitempty"`
	BodySize int64  `json:",omitempty"`
}

type response struct {
	ID            int64
	Err           string     `json:",omitempty"`
	KnownCommands []string   `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}

// Command returns the GOCACHEPROG value that runs exe as a layered cache, or
// "" when it cannot be expressed (GOCACHEPROG is split on spaces).
func Command(exe, mainDir, layerDir string) string {
	for _, s := range []string{exe, mainDir, layerDir} {
		if s == "" || strings.ContainsAny(s, " \t\n") {
			return ""
		}
	}
	return exe + " " + Arg + " " + mainDir + " " + layerDir
}

// Serve speaks the GOCACHEPROG protocol on in/out until "close" or EOF.
func Serve(in io.Reader, out io.Writer, mainDir, layerDir string) error {
	if err := os.MkdirAll(layerDir, 0o755); err != nil {
		return err
	}
	l := &layer{main: mainDir, dir: layerDir}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	send := func(r response) error {
		if err := enc.Encode(r); err != nil {
			return err
		}
		return w.Flush()
	}
	if err := send(response{KnownCommands: []string{"get", "put", "close"}}); err != nil {
		return err
	}
	dec := json.NewDecoder(bufio.NewReaderSize(in, 1<<20))
	for {
		var req request
		if err := dec.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var body []byte
		if req.Command == "put" && req.BodySize > 0 {
			// The body follows as a base64 JSON string, which []byte decodes.
			if err := dec.Decode(&body); err != nil {
				return err
			}
		}
		var res response
		switch req.Command {
		case "get":
			res = l.get(req.ActionID)
		case "put":
			res = l.put(req.ActionID, req.OutputID, body)
		case "close":
			return send(response{ID: req.ID})
		default:
			res = response{Err: "unknown command " + req.Command}
		}
		res.ID = req.ID
		if err := send(res); err != nil {
			return err
		}
	}
}

type layer struct {
	main string
	dir  string
}

func (l *layer) get(action []byte) response {
	if res, ok := readEntry(l.dir, action, false); ok {
		return res
	}
	if l.main != "" {
		if res, ok := readEntry(l.main, action, true); ok {
			return res
		}
	}
	return response{Miss: true}
}

func (l *layer) put(action, output, body []byte) response {
	outPath := entryPath(l.dir, output, "d")
	if err := writeAtomic(outPath, body); err != nil {
		return response{Err: err.Error()}
	}
	entry := fmt.Sprintf("v1 %x %x %20d %20d\n", action, output, len(body), time.Now().UnixNano())
	if err := writeAtomic(entryPath(l.dir, action, "a"), []byte(entry)); err != nil {
		return response{Err: err.Error()}
	}
	return response{DiskPath: outPath}
}

func entryPath(dir string, id []byte, kind string) string {
	if len(id) == 0 {
		return filepath.Join(dir, "00", "-"+kind)
	}
	return filepath.Join(dir, fmt.Sprintf("%02x", id[0]), fmt.Sprintf("%x", id)+"-"+kind)
}

// readEntry reads an action entry in the go command's own disk cache layout,
// "v1 <action hex> <output hex> <size> <unixnano>\n" pointing at the output
// file "<output hex>-d". Anything unexpected is a miss: the worst case is a
// recompile, never a wrong object.
func readEntry(dir string, action []byte, touch bool) (response, bool) {
	data, err := os.ReadFile(entryPath(dir, action, "a"))
	if err != nil {
		return response{}, false
	}
	fields := strings.Fields(string(data))
	if len(fields) != 5 || fields[0] != "v1" || fields[1] != hex.EncodeToString(action) {
		return response{}, false
	}
	output, err := hex.DecodeString(fields[2])
	if err != nil {
		return response{}, false
	}
	size, err1 := strconv.ParseInt(fields[3], 10, 64)
	nanos, err2 := strconv.ParseInt(fields[4], 10, 64)
	if err1 != nil || err2 != nil {
		return response{}, false
	}
	path := entryPath(dir, output, "d")
	info, err := os.Stat(path)
	if err != nil {
		return response{}, false
	}
	if info.IsDir() {
		// Cached executables are stored as a directory holding one file.
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) != 1 {
			return response{}, false
		}
		path = filepath.Join(path, entries[0].Name())
		if info, err = os.Stat(path); err != nil {
			return response{}, false
		}
	}
	if info.Size() != size {
		return response{}, false
	}
	if touch {
		// The go command refreshes mtimes on use so its trim keeps live
		// entries; do the same, at most hourly, for what mutation runs read.
		now := time.Now()
		if now.Sub(info.ModTime()) > time.Hour {
			_ = os.Chtimes(path, now, now)
		}
	}
	t := time.Unix(0, nanos)
	return response{OutputID: output, Size: size, Time: &t, DiskPath: path}, true
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
