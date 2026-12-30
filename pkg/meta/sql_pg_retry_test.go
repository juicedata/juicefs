//go:build !nopg
// +build !nopg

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

package meta

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"xorm.io/xorm"
)

// Drive the actual XORM transaction wrapper with a single-use fault.
// If the commit reply is lost the driver has already recorded a commit.
type pgFaultDriver struct {
	driver.Connector
	driver.Conn
	beginErr, commitErr        error
	begins, commits, rollbacks int
}

func (d *pgFaultDriver) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *pgFaultDriver) Close() error                                 { return nil }
func (d *pgFaultDriver) Begin() (driver.Tx, error) {
	d.begins++
	if d.begins == 1 && d.beginErr != nil {
		return nil, d.beginErr
	}
	return d, nil
}
func (d *pgFaultDriver) Commit() error {
	d.commits++
	if d.commits == 1 {
		return d.commitErr
	}
	return nil
}
func (d *pgFaultDriver) Rollback() error {
	d.rollbacks++
	return nil
}

func TestPGFaultBoundaries(t *testing.T) {
	shutdown := &pgconn.PgError{Code: "57P01"}
	for _, tc := range []struct {
		name                              string
		begin, body, commit, want         error
		begins, calls, commits, rollbacks int
	}{
		{"begin", io.ErrUnexpectedEOF, nil, nil, nil, 2, 1, 1, 0},
		{"body", nil, io.ErrUnexpectedEOF, nil, nil, 2, 2, 1, 1},
		{"commit", nil, nil, io.EOF, io.EOF, 1, 1, 1, 0},
		{"interrupted commit", nil, nil, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF, 1, 1, 1, 0},
		{"server shutdown before commit", nil, shutdown, nil, nil, 2, 2, 1, 1},
		{"shutdown at commit", nil, nil, shutdown, shutdown, 1, 1, 1, 0},
		{"serialization at commit", nil, nil, &pgconn.PgError{Code: "40001"}, nil, 2, 2, 2, 0},
		{"deadlock at commit", nil, nil, &pgconn.PgError{Code: "40P01"}, nil, 2, 2, 2, 0},
		{"reset during statement", nil, syscall.ECONNRESET, nil, nil, 2, 2, 1, 1},
		{"broken pipe during statement", nil, syscall.EPIPE, nil, nil, 2, 2, 1, 1},
		{"reset at commit", nil, nil, syscall.ECONNRESET, syscall.ECONNRESET, 1, 1, 1, 0},
		{"denied", nil, syscall.EACCES, nil, syscall.EACCES, 1, 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, err := xorm.NewEngine("pgx", "postgres://127.0.0.1:1/probe?sslmode=disable")
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			d := &pgFaultDriver{beginErr: tc.begin, commitErr: tc.commit}
			_ = engine.DB().DB.Close()
			engine.DB().DB = sql.OpenDB(d)
			m := &dbMeta{db: engine, baseMeta: newBaseMeta("", testConfig())}
			calls := 0
			err = m.txn(func(*xorm.Session) error {
				calls++
				if calls == 1 {
					return tc.body
				}
				return nil
			})
			if err != tc.want || calls != tc.calls || d.begins != tc.begins || d.commits != tc.commits || d.rollbacks != tc.rollbacks {
				t.Fatalf("err %v, begins %d calls %d commits %d rollbacks %d", err, d.begins, calls, d.commits, d.rollbacks)
			}
		})
	}
}
