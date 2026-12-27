/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package sync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/oliverisaac/shellescape"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

// Stat has the counters to represent the progress.
type Stat struct {
	Copied           int64                            // the number of copied files
	CopiedBytes      int64                            // total amount of copied data in bytes
	Checked          int64                            // the number of checked files
	CheckedBytes     int64                            // total amount of checked data in bytes
	Deleted          int64                            // the number of deleted files
	Skipped          int64                            // the number of files skipped
	SkippedBytes     int64                            // total amount of skipped data in bytes
	Failed           int64                            // the number of files that fail to copy
	DelayDelDir      []string                         // the directories that need to be deleted
	CompletedKeys    []string                         `json:"completed_keys,omitempty"` // checkpoint: keys completed by this worker
	FailedKeys       []string                         `json:"failed_keys,omitempty"`    // checkpoint: keys failed by this worker
	MultipartUploads map[string]*multipartUploadState `json:"multipart_uploads,omitempty"`
}

const maxClusterWorkerConfigSize = 16 << 20

type clusterWorkerConfig struct {
	Source      string            `json:"source"`
	Destination string            `json:"destination"`
	Env         map[string]string `json:"env,omitempty"`
}

var completionMu sync.Mutex
var completedKeysBuf []string
var failedKeysBuf []string

func updateStats(r *Stat) {
	copied.IncrInt64(r.Copied)
	copiedBytes.IncrInt64(r.CopiedBytes)
	if checked != nil {
		checked.IncrInt64(r.Checked)
		checkedBytes.IncrInt64(r.CheckedBytes)
	}
	if deleted != nil {
		deleted.IncrInt64(r.Deleted)
	}
	skipped.IncrInt64(r.Skipped)
	skippedBytes.IncrInt64(r.SkippedBytes)
	if failed != nil {
		failed.IncrInt64(r.Failed)
	}
	handled.IncrInt64(r.Copied + r.Deleted + r.Skipped + r.Failed)
}

func httpRequest(ctx context.Context, url string, body []byte) (ans []byte, err error) {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

var sendStatMu sync.Mutex

func getMultipartUploads(uploads *workerMultipartUploads) map[string]*multipartUploadState {
	if uploads == nil {
		return nil
	}
	uploads.RLock()
	defer uploads.RUnlock()
	if len(uploads.dirtyParts) == 0 {
		return nil
	}
	dirtyUploads := make(map[string]*multipartUploadState, len(uploads.dirtyParts))
	for key, dirtyParts := range uploads.dirtyParts {
		state := uploads.uploads[key]
		if !state.isValid() || len(dirtyParts) == 0 {
			continue
		}
		parts := make(map[int]object.Part, len(dirtyParts))
		var checksums map[int]uint32
		for num := range dirtyParts {
			part, ok := state.Parts[num]
			if !ok {
				continue
			}
			parts[num] = part
			if chksum, ok := state.Checksums[num]; ok {
				if checksums == nil {
					checksums = make(map[int]uint32)
				}
				checksums[num] = chksum
			}
		}
		if len(parts) == 0 {
			continue
		}
		dirtyUploads[key] = &multipartUploadState{
			Upload:    state.Upload,
			Size:      state.Size,
			Mtime:     state.Mtime,
			Parts:     parts,
			Checksums: checksums,
		}
	}
	if len(dirtyUploads) == 0 {
		return nil
	}
	return dirtyUploads
}

func clearSentMultipartParts(workerUploads *workerMultipartUploads, uploads map[string]*multipartUploadState) {
	if workerUploads == nil || len(uploads) == 0 {
		return
	}
	workerUploads.Lock()
	defer workerUploads.Unlock()
	for key, sent := range uploads {
		dirtyParts := workerUploads.dirtyParts[key]
		if dirtyParts == nil {
			continue
		}
		for num := range sent.Parts {
			delete(dirtyParts, num)
		}
		if len(dirtyParts) == 0 {
			delete(workerUploads.dirtyParts, key)
		}
	}
}

func sendStats(addr string, multipartUploads *workerMultipartUploads) error {
	sendStatMu.Lock()
	defer sendStatMu.Unlock()
	var r Stat
	r.Skipped = skipped.Current()
	r.SkippedBytes = skippedBytes.Current()
	r.Copied = copied.Current()
	r.CopiedBytes = copiedBytes.Current()
	srcDelayDelMu.Lock()
	r.DelayDelDir = srcDelayDel
	srcDelayDel = make([]string, 0)
	srcDelayDelMu.Unlock()
	completionMu.Lock()
	r.CompletedKeys = completedKeysBuf
	r.FailedKeys = failedKeysBuf
	completedKeysBuf = make([]string, 0)
	failedKeysBuf = make([]string, 0)
	completionMu.Unlock()
	if checked != nil {
		r.Checked = checked.Current()
		r.CheckedBytes = checkedBytes.Current()
	}
	if deleted != nil {
		r.Deleted = deleted.Current()
	}
	if failed != nil {
		r.Failed = failed.Current()
	}
	r.MultipartUploads = getMultipartUploads(multipartUploads)
	d, _ := json.Marshal(r)
	reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ans, err := httpRequest(reqCtx, fmt.Sprintf("http://%s/stats", addr), d)
	if err != nil || string(ans) != "OK" {
		srcDelayDelMu.Lock()
		srcDelayDel = append(srcDelayDel, r.DelayDelDir...)
		srcDelayDelMu.Unlock()
		completionMu.Lock()
		completedKeysBuf = append(r.CompletedKeys, completedKeysBuf...)
		failedKeysBuf = append(r.FailedKeys, failedKeysBuf...)
		completionMu.Unlock()
		if errors.Is(err, syscall.ECONNREFUSED) {
			logger.Errorf("the management process has been stopped, so the worker process now exits")
			return err
		}
		logger.Errorf("update stats: %s %s", string(ans), err)
		if err != nil {
			return err
		}
		return fmt.Errorf("update stats: %s", string(ans))
	} else {
		skipped.IncrInt64(-r.Skipped)
		skippedBytes.IncrInt64(-r.SkippedBytes)
		copied.IncrInt64(-r.Copied)
		copiedBytes.IncrInt64(-r.CopiedBytes)
		if checked != nil {
			checked.IncrInt64(-r.Checked)
			checkedBytes.IncrInt64(-r.CheckedBytes)
		}
		if deleted != nil {
			deleted.IncrInt64(-r.Deleted)
		}
		if failed != nil {
			failed.IncrInt64(-r.Failed)
		}
		clearSentMultipartParts(multipartUploads, r.MultipartUploads)
	}
	return nil
}

func startManager(ctx context.Context, config *Config, tasks <-chan object.Object, checkpointMgr *CheckpointManager) (string, func(), error) {
	if config.workerActivity == nil {
		config.workerActivity = &workerActivity{}
	}
	config.workerActivity.last.Store(0)
	config.workerActivity.unconfirmed.Store(0)
	mux := http.NewServeMux()
	mux.HandleFunc("/fetch", func(w http.ResponseWriter, req *http.Request) {
		if ctx.Err() != nil {
			_, _ = w.Write([]byte("[]"))
			return
		}
		var objs []object.Object
		var total int64
		var obj object.Object
		var ok bool
		select {
		case obj, ok = <-tasks:
			if !ok {
				_, _ = w.Write([]byte("[]"))
				return
			}
		case <-ctx.Done():
			_, _ = w.Write([]byte("[]"))
			return
		case <-req.Context().Done():
			return
		}
		objs = append(objs, obj)
		total += obj.Size()
	LOOP:
		for len(objs) < 100 && total < 400<<20 {
			select {
			case obj = <-tasks:
				if obj == nil {
					break LOOP
				}
				objs = append(objs, obj)
				total += obj.Size()
			default:
				break LOOP
			}
		}
		if checkpointMgr != nil {
			for i, o := range objs {
				nsize := o.Size()
				base := withoutSize(o)
				if base.Size() > multipartCheckpointThreshold && (nsize == base.Size() || nsize == markChecksum) {
					if cp := checkpointMgr.GetMultipartCheckpoint(base.Key(), base.Size(), base.Mtime()); cp != nil {
						objs[i] = withMultipart(o, cp)
					}
				}
			}
		}
		d, err := marshalObjects(objs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		logger.Debugf("send %d objects(%s) to %s", len(objs), humanize.IBytes(uint64(total)), req.RemoteAddr)
		config.workerActivity.touch()
		_, _ = w.Write(d)
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "POST" {
			http.Error(w, "POST required", http.StatusBadRequest)
			return
		}
		d, err := io.ReadAll(req.Body)
		if err != nil {
			logger.Errorf("read: %s", err)
			return
		}
		var r Stat
		err = json.Unmarshal(d, &r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		config.workerActivity.touch()
		updateStats(&r)
		srcDelayDelMu.Lock()
		srcDelayDel = append(srcDelayDel, r.DelayDelDir...)
		srcDelayDelMu.Unlock()
		if checkpointMgr != nil {
			for key, state := range r.MultipartUploads {
				checkpointMgr.PutMultipartCheckpoint(key, state)
			}
			for _, key := range r.CompletedKeys {
				checkpointMgr.MarkCompleted(key)
			}
			for _, key := range r.FailedKeys {
				checkpointMgr.MarkFailed(key)
			}
		}
		logger.Debugf("receive stats %+v from %s", r, req.RemoteAddr)
		_, _ = w.Write([]byte("OK"))
	})
	var addr string
	u, err := url.Parse("ssh://" + config.Workers[0])
	if err != nil {
		return "", nil, fmt.Errorf("invalid worker address %s: %s", config.Workers[0], err)
	}
	if config.ManagerAddr != "" {
		addr = config.ManagerAddr
		if strings.HasPrefix(addr, ":") || strings.Contains(addr, "0.0.0.0") {
			ip, err := utils.GetLocalIp(net.JoinHostPort(u.Host, "22"))
			if err != nil {
				return "", nil, fmt.Errorf("get local ip: %s", err)
			}
			addr = ip + addr
		}
	} else {
		ip, err := utils.GetLocalIp(net.JoinHostPort(u.Host, "22"))
		if err != nil {
			return "", nil, fmt.Errorf("not found local ip: %s", err)
		}
		logger.Debugf("Use local ip %s", ip)
		addr = ip
	}

	if !strings.Contains(addr, ":") {
		addr += ":"
	}

	l, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, fmt.Errorf("listen: %s", err)
	}
	logger.Infof("Listen at %s", l.Addr())
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	stop := func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
	}
	return l.Addr().String(), stop, nil
}

// retryUnfinished runs once all workers have exited. Pending keys left in the checkpoint
// were dispatched but never acknowledged (e.g. the worker was lost), so retry them together
// with the failed keys once, unless they exceed 20% of the objects in this run.
// resumed is the number of objects handled by previous runs.
func retryUnfinished(ctx context.Context, src, dst object.ObjectStorage, config *Config, checkpointMgr *CheckpointManager, resumed int64) {
	objs, nFailed := checkpointMgr.unfinishedObjects()
	if len(objs) == 0 {
		return
	}
	// A lost worker may still be copying the same objects. Writing in place (--inplace or a backend
	// that writes in place), it could leave a partial object after the retry succeeded.
	if config.Inplace || dst.Limits().PutInplace {
		logger.Warnf("Skip retrying %d unfinished objects (%d failed) when writing in place, please run sync again", len(objs), nFailed)
		return
	}
	incrHandled(0)
	total := handled.GetTotal() - resumed
	if int64(len(objs))*5 > total {
		logger.Warnf("Too many unfinished objects (%d of %d, %d failed) to retry, please run sync again", len(objs), total, nFailed)
		return
	}
	logger.Infof("Retry %d unfinished objects (%d failed)", len(objs), nFailed)
	// failed objects will be handled again
	nFailed = min(nFailed, failed.Current())
	failed.IncrInt64(-nFailed)
	handled.IncrInt64(-nFailed)

	tasks := make(chan object.Object, config.Threads)
	go func() {
		defer close(tasks)
		for _, o := range objs {
			select {
			case tasks <- o:
			case <-ctx.Done():
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for range config.Threads {
		wg.Go(func() {
			worker(ctx, tasks, src, dst, config, checkpointMgr, checkpointMgr)
		})
	}
	wg.Wait()
}

func findSelfPath() (string, error) {
	program := os.Args[0]
	if strings.Contains(program, "/") {
		path, err := filepath.Abs(program)
		if err != nil {
			return "", fmt.Errorf("resolve path %s: %s", program, err)
		}
		return path, nil
	}
	for _, searchPath := range strings.Split(os.Getenv("PATH"), ":") {
		if searchPath != "" {
			p := filepath.Join(searchPath, program)
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("can't find path for %s", program)
}

func prepareWorkerCommand(host, address, path string, config *Config) ([]string, []byte, error) {
	workerArgs := append([]string(nil), os.Args[1:]...)
	var foundSource, foundDestination bool
	for i, arg := range workerArgs {
		if arg == config.clusterSource {
			workerArgs[i] = utils.RemovePassword(config.clusterSource)
			foundSource = true
		}
		if arg == config.clusterDestination {
			workerArgs[i] = utils.RemovePassword(config.clusterDestination)
			foundDestination = true
		}
	}
	if !foundSource || !foundDestination {
		return nil, nil, fmt.Errorf("can't locate source or destination in command arguments")
	}

	payload, err := json.Marshal(clusterWorkerConfig{
		Source:      config.clusterSource,
		Destination: config.clusterDestination,
		Env:         config.Env,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal worker config: %s", err)
	}

	args := []string{"-o", "BatchMode=yes", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4", host, path}
	args = append(args, workerArgs...)
	args = append(args, "--manager", address)
	if !config.Verbose && !config.Quiet {
		args = append(args, "-q")
	}
	return shellescape.EscapeArgs(args), payload, nil
}

// ReadClusterWorkerConfig reads storage URLs and environment variables from worker stdin.
func ReadClusterWorkerConfig(r io.Reader) (string, string, map[string]string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxClusterWorkerConfigSize+1))
	if err != nil {
		return "", "", nil, fmt.Errorf("read worker config: %s", err)
	}
	if len(data) > maxClusterWorkerConfigSize {
		return "", "", nil, fmt.Errorf("worker config is too large")
	}
	var config clusterWorkerConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return "", "", nil, fmt.Errorf("unmarshal worker config: %s", err)
	}
	if config.Source == "" || config.Destination == "" {
		return "", "", nil, fmt.Errorf("worker config is missing source or destination")
	}
	return config.Source, config.Destination, config.Env, nil
}

// defaultWorkerIdleTimeout bounds a cancelled sync after a worker stops fetching
// jobs or posting stats. Each manager session keeps its own deadline.
const defaultWorkerIdleTimeout = 15 * time.Second

type workerActivity struct {
	last        atomic.Int64
	idleFor     time.Duration
	unconfirmed atomic.Int32
}

// recordRemoteExit notes that a local SSH session ended. A zero exit that we
// did not kill means the remote command finished. Killing the session, or any
// other exit, is not confirmation that the remote worker stopped.
func (a *workerActivity) recordRemoteExit(killed bool, waitErr error) {
	if a == nil {
		return
	}
	if killed || waitErr != nil {
		a.unconfirmed.Add(1)
	}
}

func (a *workerActivity) remoteExitConfirmed() bool {
	return a == nil || a.unconfirmed.Load() == 0
}

func (a *workerActivity) touch() {
	if a != nil {
		a.last.Store(time.Now().UnixNano())
	}
}

func (a *workerActivity) idleTimeout() time.Duration {
	if a == nil || a.idleFor <= 0 {
		return defaultWorkerIdleTimeout
	}
	return a.idleFor
}

func (a *workerActivity) fresh(window time.Duration) bool {
	if a == nil || window <= 0 {
		return false
	}
	last := a.last.Load()
	return last != 0 && time.Since(time.Unix(0, last)) < window
}

func launchWorker(ctx context.Context, address string, config *Config, wg *sync.WaitGroup) {
	cancellable := func(name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		isolateWorkerProcess(cmd)
		// Bound the wait for output pipes inherited by transport subprocesses.
		cmd.WaitDelay = time.Second
		return cmd
	}
	workers := strings.Split(strings.Join(config.Workers, ","), ",")
	for _, host := range workers {
		wg.Add(1)
		go func(host string) {
			defer wg.Done()
			// copy
			path, err := findSelfPath()
			if err != nil {
				logger.Errorf("find self path: %s", err)
				return
			}
			rpath := filepath.Join("/tmp", filepath.Base(path))
			cmd := cancellable("rsync", "-a", "-e", "ssh -o StrictHostKeyChecking=no -o PasswordAuthentication=no", path, host+":"+rpath)
			output, err := cmd.CombinedOutput()
			logger.Debugf("exec: %q,err: %s", cmd.String(), string(output))
			if err != nil && ctx.Err() == nil {
				// fallback to scp
				cmd = cancellable("scp", "-o", "StrictHostKeyChecking=no", "-o", "PasswordAuthentication=no", path, host+":"+rpath)
				output, err = cmd.CombinedOutput()
				logger.Debugf("exec: %q,err: %s", cmd.String(), string(output))
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				logger.Errorf("copy itself to %q: %s", host, err)
				return
			}
			// launch itself
			args, payload, err := prepareWorkerCommand(host, address, rpath, config)
			if err != nil {
				logger.Errorf("prepare worker command for %q: %s", host, err)
				return
			}
			defer clear(payload)
			logger.Debugf("launch worker command args: [ssh, %q]", strings.Join(args, ", "))
			// Cancellation bounds how long the local SSH session may stay up.
			// The remote command can outlive a killed client, so a checkpoint
			// is kept only when this session exits by itself.
			cmd = exec.Command("ssh", args...)
			setWorkerProcessGroup(cmd)
			cmd.WaitDelay = time.Second
			cmd.Stdin = bytes.NewReader(payload)
			stderr, err := cmd.StderrPipe()
			if err != nil {
				logger.Errorf("redirect stderr: %s", err)
			}
			err = cmd.Start()
			if err != nil {
				logger.Errorf("start itself at %q: %s", host, err)
				return
			}
			logger.Infof("launch a worker on %q", host)
			exited := make(chan struct{})
			killedCh := make(chan bool, 1)
			go func() {
				killedCh <- keepRemoteWorker(ctx, cmd, config.workerActivity, exited)
			}()
			finished := make(chan struct{}, 1)
			var logRe = regexp.MustCompile(`^.*<([A-Z]+)>: (.*)`)
			go func() {
				if stderr == nil {
					finished <- struct{}{}
					return
				}
				r := bufio.NewReader(stderr)
				for {
					line, err := r.ReadString('\n')
					if err != nil || len(line) == 0 {
						finished <- struct{}{}
						return
					}
					line = strings.TrimSuffix(line, "\n")

					var level, content string
					if matches := logRe.FindStringSubmatch(line); len(matches) >= 3 {
						level = matches[1]
						content = matches[2]
					} else {
						level = "INFO"
						content = line
					}

					switch level {
					case "ERROR":
						logger.Errorf("[%q] %s", host, content)
					case "WARNING":
						logger.Warnf("[%q] %s", host, content)
					case "DEBUG":
						logger.Debugf("[%q] %s", host, content)
					default:
						logger.Infof("[%q] %s", host, content)
					}
				}
			}()
			err = cmd.Wait()
			close(exited)
			killed := <-killedCh
			if ctx.Err() != nil {
				select {
				case <-finished:
				case <-time.After(200 * time.Millisecond):
				}
			} else {
				<-finished
			}
			config.workerActivity.recordRemoteExit(killed, err)
			if err != nil && ctx.Err() == nil {
				logger.Errorf("%q: %s", host, err)
			}
		}(host)
	}
}

// keepRemoteWorker waits for ssh to exit on its own, then kills the local
// session. The wait is one idle budget and is not extended when stats keep
// arriving, so a chatty or stuck worker cannot hold shutdown open. The bool
// reports that the local process was killed; that is not remote confirmation.
func keepRemoteWorker(ctx context.Context, cmd *exec.Cmd, activity *workerActivity, exited <-chan struct{}) bool {
	select {
	case <-exited:
		return false
	case <-ctx.Done():
	}
	idle := activity.idleTimeout()
	if activity.fresh(idle) {
		timer := time.NewTimer(idle)
		select {
		case <-exited:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	killWorkerProcess(cmd)
	return true
}

func marshalObjects(objs []object.Object) ([]byte, error) {
	var arr []map[string]interface{}
	for _, o := range objs {
		cp := multipartCheckpoint(o)
		o = withoutMultipart(o)
		nsize := o.Size()
		o = withoutSize(o)
		obj := object.MarshalObject(o)
		if nsize != o.Size() {
			obj["nsize"] = nsize
		}
		if cp != nil {
			obj["multipart_checkpoint"] = cp
		}
		arr = append(arr, obj)
	}
	return json.MarshalIndent(arr, "", " ")
}

func unmarshalObjects(d []byte) ([]object.Object, error) {
	var arr []map[string]interface{}
	err := json.Unmarshal(d, &arr)
	if err != nil {
		return nil, err
	}
	var objs []object.Object
	for _, m := range arr {
		obj := object.UnmarshalObject(m)
		if nsize, ok := m["nsize"]; ok {
			obj = withSize(obj, int64(nsize.(float64)))
		}
		if cpRaw, ok := m["multipart_checkpoint"]; ok {
			cpBytes, err := json.Marshal(cpRaw)
			if err == nil {
				var cp multipartUploadState
				if err := json.Unmarshal(cpBytes, &cp); err == nil {
					obj = withMultipart(obj, &cp)
				}
			}
		}
		objs = append(objs, obj)
	}
	return objs, nil
}

func fetchJobs(ctx context.Context, tasks chan<- object.Object, config *Config, uploads multipartUploads) {
	defer close(tasks)
	for {
		url := fmt.Sprintf("http://%s/fetch", config.Manager)
		ans, err := httpRequest(ctx, url, nil)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Errorf("fetch jobs: %s", err)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
			continue
		}
		var jobs []object.Object
		jobs, err = unmarshalObjects(ans)
		if err != nil {
			logger.Errorf("Unmarshal %s: %s", string(ans), err)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
			continue
		}
		logger.Debugf("got %d jobs", len(jobs))
		if len(jobs) == 0 {
			logger.Infof("no more jobs")
			return
		}
		for _, obj := range jobs {
			if cp := multipartCheckpoint(obj); cp != nil {
				if uploads != nil {
					uploads.PutMultipartCheckpoint(obj.Key(), cp)
				}
				obj = withoutMultipart(obj)
			}
			select {
			case tasks <- obj:
			case <-ctx.Done():
				return
			}
		}
	}
}
