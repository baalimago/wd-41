package wsinject

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/baalimago/go_away_boilerplate/pkg/ancli"
	"github.com/fsnotify/fsnotify"
)

type Fileserver struct {
	masterPath  string
	mirrorPath  string
	forceReload bool
	expectTLS   bool
	wsPort      int
	wsPath      string
	watcher     *fsnotify.Watcher

	pageReloadChan        chan string
	wsDispatcher          sync.Map
	wsDispatcherStarted   *bool
	wsDispatcherStartedMu *sync.Mutex
}

var ErrNoHeaderTagFound = errors.New("no header tag found")

const deltaStreamer = `<!-- This script has been injected by wd-41 and allows hot reloads -->
<script type="module" src="/delta-streamer.js"></script>`

func NewFileServer(wsPort int, wsPath string, forceReload, expectTLS bool) *Fileserver {
	mirrorDir, err := os.MkdirTemp("", "wd-41_*")
	if err != nil {
		panic(err)
	}
	started := false
	return &Fileserver{
		mirrorPath:            mirrorDir,
		wsPort:                wsPort,
		wsPath:                wsPath,
		expectTLS:             expectTLS,
		forceReload:           forceReload,
		pageReloadChan:        make(chan string),
		wsDispatcher:          sync.Map{},
		wsDispatcherStarted:   &started,
		wsDispatcherStartedMu: &sync.Mutex{},
	}
}

func (fs *Fileserver) mirrorFile(origPath string) error {
	relativePath, err := filepath.Rel(fs.masterPath, origPath)
	if err != nil {
		return fmt.Errorf("failed to get relative path for: '%v', err: %v", origPath, err)
	}
	fileB, err := os.ReadFile(origPath)
	if err != nil {
		return fmt.Errorf("failed to read file on path: '%v', err: %v", origPath, err)
	}
	injected, injectedBytes, err := injectWebsocketScript(fileB)
	if err != nil {
		return fmt.Errorf("failed to inject websocket script: %v", err)
	}
	if injected {
		ancli.PrintfNotice("injected delta-streamer script loading tag in: '%v'", origPath)
	}
	mirroredPath := filepath.Join(fs.mirrorPath, relativePath)
	relativePathDir := filepath.Dir(mirroredPath)
	err = os.MkdirAll(relativePathDir, 0o755)
	if err != nil {
		return fmt.Errorf("failed to create relative dir: '%v', error: %v", relativePathDir, err)
	}
	err = os.WriteFile(mirroredPath, injectedBytes, 0o755)
	if err != nil {
		return fmt.Errorf("failed to write mirrored file: %w", err)
	}
	return nil
}

func (fs *Fileserver) mirrorMaker(p string, info os.DirEntry, err error) error {
	if err != nil {
		return err
	}
	if info.IsDir() {
		err = fs.watcher.Add(p)
		if err != nil {
			return fmt.Errorf("failed to add recursive path: %v", err)
		}
		return nil
	}

	return fs.mirrorFile(p)
}

func (fs *Fileserver) writeDeltaStreamerScript() error {
	tlsS := ""
	if fs.expectTLS {
		tlsS = "s"
	}
	err := os.WriteFile(
		path.Join(fs.mirrorPath, "delta-streamer.js"),
		[]byte(fmt.Sprintf(deltaStreamerSourceCode, tlsS, fs.wsPort, fs.wsPath, fs.forceReload)),
		0o755)
	if err != nil {
		return fmt.Errorf("failed to write delta-streamer.js: %w", err)
	}
	return nil
}

func (fs *Fileserver) Setup(pathToMaster string) (string, error) {
	absPath, err := filepath.Abs(pathToMaster)
	if err != nil {
		return "", fmt.Errorf("failed to resolve absolute path for master: %w", err)
	}
	ancli.PrintfNotice("mirroring root: '%v'", absPath)
	fs.masterPath = absPath
	watcher, err := fsnotify.NewWatcher()
	fs.watcher = watcher
	if err != nil {
		return "", fmt.Errorf("failed to create fsnotify watcher: %w", err)
	}
	err = wsInjectMaster(absPath, fs.mirrorMaker)
	if err != nil {
		return "", fmt.Errorf("failed to create websocket injected mirror: %v", err)
	}
	err = fs.writeDeltaStreamerScript()
	if err != nil {
		return "", fmt.Errorf("failed to write delta streamer file: %w", err)
	}
	return fs.mirrorPath, nil
}

// Start listening to file events, update mirror and stream notifications
// on which files to update
func (fs *Fileserver) Start(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case fsEv, ok := <-fs.watcher.Events:
			if !ok {
				return errors.New("fsnotify watcher event channel closed")
			}
			fs.handleFileEvent(fsEv)
		case fsErr, ok := <-fs.watcher.Errors:
			if !ok {
				return errors.New("fsnotify watcher error channel closed")
			}
			return fsErr
		}
	}
}

func (fs *Fileserver) notifyPageUpdate(fileName string) {
	relPath, err := filepath.Rel(fs.masterPath, fileName)
	if err != nil {
		ancli.Errf("failed to get relative path for: '%v', err: %v", fileName, err)
		return
	}
	fs.pageReloadChan <- "/" + filepath.ToSlash(relPath)
}

func (fs *Fileserver) handleFileEvent(fsEv fsnotify.Event) {
	if !fsEv.Has(fsnotify.Write) && !fsEv.Has(fsnotify.Create) && !fsEv.Has(fsnotify.Rename) {
		return
	}
	info, err := os.Stat(fsEv.Name)
	if err != nil {
		// The path may already be gone, for example a renamed-away temp file
		if !errors.Is(err, os.ErrNotExist) {
			ancli.Errf("failed to stat changed path: '%v', err: %v", fsEv.Name, err)
		}
		return
	}
	if info.IsDir() {
		if fsEv.Has(fsnotify.Create) || fsEv.Has(fsnotify.Rename) {
			if err := wsInjectMaster(fsEv.Name, fs.mirrorMaker); err != nil {
				ancli.Errf("failed to watch created directory: '%v', err: %v", fsEv.Name, err)
			}
		}
		return
	}
	ancli.PrintfNotice("noticed file change in orig file: '%v'", fsEv.Name)
	if err := fs.mirrorFile(fsEv.Name); err != nil {
		ancli.Errf("failed to mirror changed file: '%v', err: %v", fsEv.Name, err)
		return
	}
	fs.notifyPageUpdate(fsEv.Name)
}

func wsInjectMaster(root string, do func(path string, d fs.DirEntry, err error) error) error {
	return filepath.WalkDir(root, do)
}

func injectScript(html []byte, scriptTag string) ([]byte, error) {
	htmlStr := string(html)

	// Find the location of the closing `</header>` tag
	idx := strings.Index(htmlStr, "</head>")
	if idx == -1 {
		return html, ErrNoHeaderTagFound
	}

	var buf bytes.Buffer

	// Write the HTML up to the closing `</head>` tag
	_, err := buf.WriteString(htmlStr[:idx])
	if err != nil {
		return nil, fmt.Errorf("failed to write pre: %w", err)
	}

	_, err = buf.WriteString(scriptTag)
	if err != nil {
		return nil, fmt.Errorf("failed to write script tag: %w", err)
	}

	_, err = buf.WriteString(htmlStr[idx:])
	if err != nil {
		return nil, fmt.Errorf("failed to write post: %w", err)
	}

	return buf.Bytes(), nil
}

func injectWebsocketScript(b []byte) (bool, []byte, error) {
	contentType := http.DetectContentType(b)
	injected := false
	// Only act on html files
	if !strings.Contains(contentType, "text/html") {
		return injected, b, nil
	}
	b, err := injectScript(b, deltaStreamer)
	injected = true
	if err != nil {
		if !errors.Is(err, ErrNoHeaderTagFound) {
			return injected, nil, fmt.Errorf("failed to inject script tag: %w", err)
		} else {
			injected = false
		}
	}

	return injected, b, nil
}
