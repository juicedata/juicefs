//go:build !nopg
// +build !nopg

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
	"net"
	"testing"
)

func TestNewClientWithErrorPostgresUnavailable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	uri := "postgres://user:pass@" + addr + "/juicefs?sslmode=disable&connect_timeout=1"
	m, err := NewClientWithError(uri, nil)
	if err == nil {
		_ = m.Shutdown()
		t.Fatal("connected to a closed port")
	}
	if m != nil {
		t.Fatalf("got meta %v after connection failure", m)
	}
}
