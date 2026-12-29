/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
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

package meta

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewClientWithErrorUnsupportedDriver(t *testing.T) {
	m, err := NewClientWithError("unsupported://localhost/db", nil)
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("got meta=%v err=%v, want unsupported driver error", m, err)
	}
	if m != nil {
		t.Fatalf("got meta %v for unsupported driver", m)
	}
}

func TestNewClientWithErrorDriverFailure(t *testing.T) {
	const driver = "init-error-test"
	metaDrivers[driver] = func(string, string, *Config) (Meta, error) {
		return nil, errors.New("dial failed")
	}
	defer delete(metaDrivers, driver)

	m, err := NewClientWithError(driver+"://localhost/db", nil)
	if err == nil || !strings.Contains(err.Error(), "dial failed") {
		t.Fatalf("got meta=%v err=%v, want dial error", m, err)
	}
	if m != nil {
		t.Fatalf("got meta %v after driver failure", m)
	}
}

func TestNewClientWithErrorWithoutScheme(t *testing.T) {
	m, err := NewClientWithError("bad%", nil)
	if err == nil || m != nil {
		t.Fatalf("got meta=%v err=%v, want URI parse error", m, err)
	}
}

func TestNewClientWithErrorPasswordFileError(t *testing.T) {
	t.Setenv("META_PASSWORD", "")
	t.Setenv("META_PASSWORD_FILE", filepath.Join(t.TempDir(), "missing"))
	m, err := NewClientWithError("mysql://user@localhost/db", nil)
	if err == nil || m != nil {
		t.Fatalf("got meta=%v err=%v, want password file error", m, err)
	}
}

func TestNewClientWithErrorPasswordInjection(t *testing.T) {
	const driver = "mysql"
	old, exists := metaDrivers[driver]
	defer func() {
		if exists {
			metaDrivers[driver] = old
		} else {
			delete(metaDrivers, driver)
		}
	}()
	var gotAddr string
	metaDrivers[driver] = func(_, addr string, _ *Config) (Meta, error) {
		gotAddr = addr
		return nil, errors.New("stop after capture")
	}
	t.Setenv("META_PASSWORD", "s3cret")
	m, err := NewClientWithError("mysql://user@localhost:3306/db?timeout=1s", nil)
	if err == nil || m != nil {
		t.Fatalf("got meta=%v err=%v, want driver error", m, err)
	}
	if want := "user:s3cret@localhost:3306/db?timeout=1s"; gotAddr != want {
		t.Fatalf("driver address = %q, want %q", gotAddr, want)
	}
}

func TestNewClientWithErrorSuccess(t *testing.T) {
	m, err := NewClientWithError("sqlite3://"+filepath.Join(t.TempDir(), "meta.db"), DefaultConf())
	if err != nil {
		t.Fatalf("initialize sqlite metadata: %v", err)
	}
	defer m.Shutdown()
}

func TestNewClientSuccess(t *testing.T) {
	m := NewClient("sqlite3://"+filepath.Join(t.TempDir(), "meta.db"), DefaultConf())
	if m == nil {
		t.Fatal("NewClient returned nil on valid SQLite metadata")
	}
	defer m.Shutdown()
}

func TestNewClientFatalOnError(t *testing.T) {
	oldExit := logger.ExitFunc
	exitCode := -1
	logger.ExitFunc = func(code int) { exitCode = code }
	defer func() { logger.ExitFunc = oldExit }()

	if m := NewClient("unsupported://localhost/db", nil); m != nil {
		t.Fatalf("got meta %v from failed NewClient", m)
	}
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}
}
