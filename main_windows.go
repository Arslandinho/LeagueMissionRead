package main

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	queryProcessPath = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryFullProcessImageNameW")
	getTCPTable      = syscall.NewLazyDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")
	messageBox       = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Second)
	message, err := run(ctx, os.Args[1:])
	cancel()
	icon := uintptr(0x40) // Information
	if err != nil {
		message = err.Error()
		icon = 0x30 // Warning
	}
	if slices.Contains(os.Args[1:], "--console") {
		fmt.Println(message)
	} else {
		title, _ := syscall.UTF16PtrFromString("League Mission Read")
		body, _ := syscall.UTF16PtrFromString(message)
		messageBox.Call(0, uintptr(unsafe.Pointer(body)), uintptr(unsafe.Pointer(title)), icon|0x10000)
	}
	if err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (string, error) {
	for _, arg := range args {
		if arg != "--check" && arg != "--console" {
			return "", errors.New("Usage: LeagueMissionRead.exe [--check] [--console]")
		}
	}
	client, err := findLeagueClient()
	if err != nil {
		return "", err
	}
	defer client.http.CloseIdleConnections()
	return clearNotifications(ctx, client, slices.Contains(args, "--check"))
}

func findLeagueClient() (leagueClient, error) {
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return leagueClient{}, fmt.Errorf("couldn't look for the running League client: %w", err)
	}
	defer syscall.CloseHandle(snapshot)

	var ids []uint32
	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	for err = syscall.Process32First(snapshot, &entry); err == nil; err = syscall.Process32Next(snapshot, &entry) {
		if strings.EqualFold(syscall.UTF16ToString(entry.ExeFile[:]), "LeagueClient.exe") {
			ids = append(ids, entry.ProcessID)
		}
	}
	if !errors.Is(err, syscall.ERROR_NO_MORE_FILES) {
		return leagueClient{}, fmt.Errorf("couldn't look for the running League client: %w", err)
	}
	if len(ids) == 0 {
		return leagueClient{}, errors.New("Open League of Legends, sign in, and run this tool from the home screen")
	}
	if len(ids) > 1 {
		return leagueClient{}, errors.New("More than one League client is running. Close the other client and try again")
	}
	pid := ids[0]
	process, err := syscall.OpenProcess(0x1000, false, pid) // PROCESS_QUERY_LIMITED_INFORMATION
	if err != nil {
		return leagueClient{}, fmt.Errorf("couldn't access the running League client: %w", err)
	}
	defer syscall.CloseHandle(process)

	var path [32768]uint16
	size := uint32(len(path))
	ok, _, err := queryProcessPath.Call(uintptr(process), 0, uintptr(unsafe.Pointer(&path[0])), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return leagueClient{}, fmt.Errorf("couldn't locate the running League client: %w", err)
	}
	lockfile := filepath.Join(filepath.Dir(syscall.UTF16ToString(path[:size])), "lockfile")
	data, err := os.ReadFile(lockfile)
	if err != nil {
		return leagueClient{}, errors.New("League's local connection isn't ready. Wait for the signed-in home screen and try again")
	}
	fields := strings.Split(strings.TrimSpace(string(data)), ":")
	if len(fields) != 5 || fields[0] != "LeagueClient" || fields[1] != strconv.FormatUint(uint64(pid), 10) || fields[3] == "" || fields[4] != "https" {
		return leagueClient{}, errors.New("League's local connection details don't match the running client. Try again after it loads")
	}
	port, err := strconv.ParseUint(fields[2], 10, 16)
	if err != nil || port == 0 {
		return leagueClient{}, errors.New("League's local connection has an invalid port")
	}
	address := net.JoinHostPort("127.0.0.1", strconv.FormatUint(port, 10))
	return leagueClient{
		baseURL:  "https://" + address,
		password: fields[3],
		http: &http.Client{
			Transport: &http.Transport{
				DialContext:         leagueDialer(address, pid),
				TLSHandshakeTimeout: 3 * time.Second,
				IdleConnTimeout:     10 * time.Second,
				// League uses a private TLS certificate. leagueDialer identifies the
				// peer by the owning Windows process before any credentials are sent.
				TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true},
			},
			Timeout:       4 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func leagueDialer(address string, pid uint32) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, target string) (net.Conn, error) {
		if network != "tcp" || target != address {
			return nil, errors.New("unexpected connection destination")
		}
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp4", address)
		if err != nil {
			return nil, err
		}
		// Look up the server side of this established connection, with the
		// endpoints reversed from our socket's point of view.
		server := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
		client := conn.LocalAddr().(*net.TCPAddr).AddrPort()
		if !socketOwnedBy(server, client, pid) {
			conn.Close()
			return nil, errors.New("Windows couldn't verify that the connection belongs to the running League client")
		}
		return conn, nil
	}
}

func socketOwnedBy(local, remote netip.AddrPort, pid uint32) bool {
	const (
		ownerPIDConnections = 4
		insufficientBuffer  = 122
		rowSize             = 24
	)
	buf := make([]byte, 16384)
	for attempt := 0; attempt < 3; attempt++ {
		size := uint32(len(buf))
		code, _, _ := getTCPTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, syscall.AF_INET, ownerPIDConnections, 0)
		if code == insufficientBuffer && size > uint32(len(buf)) && size <= 4<<20 {
			buf = make([]byte, size)
			continue
		}
		if code != 0 || size < 4 || size > uint32(len(buf)) {
			return false
		}
		count := int(binary.LittleEndian.Uint32(buf[:4]))
		if count > (int(size)-4)/rowSize {
			return false
		}
		localIP, remoteIP := local.Addr().Unmap().As4(), remote.Addr().Unmap().As4()
		for index := 0; index < count; index++ {
			row := buf[4+index*rowSize:][:rowSize]
			if binary.LittleEndian.Uint32(row[20:24]) == pid &&
				[4]byte(row[4:8]) == localIP && binary.BigEndian.Uint16(row[8:10]) == local.Port() &&
				[4]byte(row[12:16]) == remoteIP && binary.BigEndian.Uint16(row[16:18]) == remote.Port() {
				return true
			}
		}
		return false
	}
	return false
}
