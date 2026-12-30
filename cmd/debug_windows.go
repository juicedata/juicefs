package cmd

/*
 * JuiceFS, Copyright 2025 Juicedata, Inc.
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

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
	"golang.org/x/sys/windows"
)

// wmic is deprecated and absent from recent Windows installs, so query the process directly.
func getprocessCommandLine(pid int) (string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", fmt.Errorf("cannot open process %d: %v. If the juicefs are mounted at background, Please rerun this with the admin permission.", pid, err)
	}
	defer windows.CloseHandle(h)

	var size uint32
	_ = windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, nil, 0, &size)
	if size == 0 {
		return "", fmt.Errorf("failed to find command line for pid: %d", pid)
	}
	buf := make([]byte, size)
	if err = windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), size, &size); err != nil {
		return "", fmt.Errorf("failed to read command line for pid %d: %v", pid, err)
	}
	return (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String(), nil
}

func findMountProcess(mp string) (int, error) {
	processName := filepath.Base(os.Args[0])
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("failed to list processes: %v", err)
	}
	defer windows.CloseHandle(snapshot)

	mp = strings.TrimRight(mp, "\\")
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), processName) {
			continue
		}
		cmdline, err := getprocessCommandLine(int(entry.ProcessID))
		if err != nil {
			logger.Warnf("%s", err)
			continue
		}
		args, err := windows.DecomposeCommandLine(cmdline)
		if err != nil || len(args) < 3 {
			continue
		}
		mpFound := false
		mountFound := false
		for _, arg := range args[1:] {
			if arg == "mount" {
				mountFound = true
				continue
			}
			if strings.EqualFold(strings.TrimRight(arg, "\\"), mp) {
				mpFound = true
			}
		}
		if mpFound && mountFound {
			return int(entry.ProcessID), nil
		}
	}

	return 0, fmt.Errorf("cannot find the mount process for %s", mp)
}

func getProcessUserSid(pid int) (string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)

	var token windows.Token
	err = windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token)
	if err != nil {
		return "", err
	}
	defer token.Close()

	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}

	return user.User.Sid.String(), nil

}

func getCmdMount(mp string) (uid, pid, cmd string, err error) {
	var tmpPid string
	_ = utils.WithTimeout(context.TODO(), func(context.Context) error {
		content, err := readConfig(mp)
		if err != nil {
			logger.Warnf("failed to read config file: %v", err)
		}
		cfg := vfs.Config{}
		if err := json.Unmarshal(content, &cfg); err != nil {
			logger.Warnf("failed to unmarshal config file: %v", err)
		}
		if cfg.Pid != 0 {
			tmpPid = strconv.Itoa(cfg.Pid)
		}
		return nil
	}, 3*time.Second)

	foundPid := 0
	if tmpPid != "" {
		pid = tmpPid
		foundPid, err = strconv.Atoi(pid)
		if err != nil {
			return "", "", "", fmt.Errorf("failed to parse pid: %s", pid)
		}
	} else {
		foundPid, err = findMountProcess(mp)
		if err != nil {
			return "", "", "", err
		}

		pid = strconv.Itoa(foundPid)
	}

	cmd, err = getprocessCommandLine(foundPid)
	if err != nil {
		return "", "", "", err
	}

	uid, err = getProcessUserSid(foundPid)
	if err != nil {
		return "", "", "", err
	}

	return uid, pid, cmd, nil
}
