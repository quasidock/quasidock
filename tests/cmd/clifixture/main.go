// clifixture exercises foreground CLI behavior without downloaded toolchains.
package main

import (
	"archive/tar"
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/quasidock/quasidock/internal/regkey"
	"github.com/quasidock/quasidock/internal/win32"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "mitigations":
			flags := make(map[win32.ProcessMitigationPolicy]uint32)
			for _, policy := range []win32.ProcessMitigationPolicy{
				win32.ProcessASLRPolicy, win32.ProcessExtensionPointDisablePolicy,
				win32.ProcessControlFlowGuardPolicy, win32.ProcessImageLoadPolicy,
				win32.ProcessDynamicCodePolicy, win32.ProcessSignaturePolicy,
				win32.ProcessSystemCallDisablePolicy, win32.ProcessChildProcessPolicy,
			} {
				value, err := win32.ProcessMitigationFlags(win32.GetCurrentProcess(), policy)
				if err != nil {
					panic(err)
				}
				flags[policy] = value
			}
			if err := json.NewEncoder(os.Stdout).Encode(flags); err != nil {
				panic(err)
			}
			if len(args) == 1 {
				return
			}
			if args[1] == "hold" {
				_, _ = io.Copy(io.Discard, os.Stdin)
				return
			}
			exe, err := os.Executable()
			if err != nil {
				panic(err)
			}
			child := exec.Command(exe, "mitigations")
			child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err := child.Run(); err != nil {
				panic(err)
			}
			return
		case "pipe-ping":
			conn, err := win32.DialPipeMessage(args[1], time.Now().Add(2*time.Second))
			if err != nil {
				fmt.Fprintf(os.Stderr, "dial pipe: %v\n", err)
				os.Exit(1)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			req := "GET /_ping HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n"
			if _, err := io.WriteString(conn, req); err != nil {
				fmt.Fprintf(os.Stderr, "write pipe: %v\n", err)
				os.Exit(1)
			}
			resp, err := io.ReadAll(conn)
			if err != nil {
				fmt.Fprintf(os.Stderr, "read pipe: %v\n", err)
				os.Exit(1)
			}
			_, _ = os.Stdout.Write(resp)
			return
		case "stdio-split":
			if len(args) > 1 {
				fmt.Fprint(os.Stdout, args[1])
			}
			if len(args) > 2 {
				fmt.Fprint(os.Stderr, args[2])
			}
			if len(args) > 3 {
				code, _ := strconv.Atoi(args[3])
				os.Exit(code)
			}
			return
		case "tcp-ping":
			conn, err := net.DialTimeout("tcp4", os.ExpandEnv(args[1]), 2*time.Second)
			if err != nil {
				panic(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			const message = "quasidock"
			if _, err := io.WriteString(conn, message); err != nil {
				panic(err)
			}
			var response [len(message)]byte
			if _, err := io.ReadFull(conn, response[:]); err != nil || string(response[:]) != message {
				panic(fmt.Sprintf("TCP echo: %q, %v", response, err))
			}
			fmt.Println("echo")
			if len(args) > 2 {
				if err := os.WriteFile(os.ExpandEnv(args[2]), []byte("ready"), 0600); err != nil {
					panic(err)
				}
				_ = conn.SetReadDeadline(time.Now().Add(12 * time.Second))
				_, err = conn.Read(response[:])
				var timeout net.Error
				if err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
					panic("linked connection stayed open")
				}
				if err := os.WriteFile(os.ExpandEnv(args[2]), []byte("closed"), 0600); err != nil {
					panic(err)
				}
			}
			return
		case "tcp-serve":
			listener, err := net.Listen("tcp", os.ExpandEnv(args[1]))
			if err != nil {
				panic(err)
			}
			defer listener.Close()
			if len(args) > 2 {
				if err := os.WriteFile(os.ExpandEnv(args[2]), []byte(listener.Addr().String()), 0600); err != nil {
					panic(err)
				}
			}
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
			}
		case "restart-exit":
			path := os.ExpandEnv(args[1])
			data, _ := os.ReadFile(path)
			count, _ := strconv.Atoi(string(data))
			count++
			if err := os.WriteFile(path, []byte(strconv.Itoa(count)), 0600); err != nil {
				panic(err)
			}
			fmt.Printf("attempt %d\n", count)
			code, _ := strconv.Atoi(args[2])
			os.Exit(code)
		case "allocate":
			n, _ := strconv.ParseUint(args[1], 10, 64)
			kernel := syscall.NewLazyDLL("kernel32.dll")
			p, _, _ := kernel.NewProc("VirtualAlloc").Call(0, uintptr(n), 0x3000, 4)
			if p == 0 {
				os.Exit(23)
			}
			kernel.NewProc("VirtualFree").Call(p, 0, 0x8000)
			return
		case "stats-hold":
			ready := os.ExpandEnv(args[1])
			memory := make([]byte, 32<<20)
			for i := range memory {
				memory[i] = byte(i)
			}
			if err := os.WriteFile(ready+".io", memory[:1<<20], 0o600); err != nil {
				panic(err)
			}
			data, err := os.ReadFile(ready + ".io")
			if err != nil || len(data) != 1<<20 {
				panic("stats fixture read failed")
			}
			if err := os.WriteFile(ready, nil, 0o600); err != nil {
				panic(err)
			}
			for {
				for i := range memory {
					memory[i]++
				}
				runtime.KeepAlive(memory)
				time.Sleep(10 * time.Millisecond)
			}
		case "wait-path":
			if err := os.WriteFile(args[1], []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
				panic(err)
			}
			for {
				if _, err := os.Stat(args[2]); err == nil {
					code, _ := strconv.Atoi(args[3])
					os.Exit(code)
				}
				time.Sleep(10 * time.Millisecond)
			}
		case "duplex":
			if _, err := io.Copy(io.MultiWriter(os.Stdout, os.Stderr), os.Stdin); err != nil {
				os.Exit(5)
			}
			return
		case "console-info", "console-read", "console-size", "console-volume", "console-write-input":
			for _, which := range []win32.DWORD{win32.STD_INPUT_HANDLE, win32.STD_OUTPUT_HANDLE, win32.STD_ERROR_HANDLE} {
				var mode win32.DWORD
				if !win32.GetConsoleMode(win32.GetStdHandle(which), &mode) {
					os.Exit(96)
				}
			}
			viewport := func() win32.COORD {
				return win32.ConsoleViewport(win32.GetStdHandle(win32.STD_OUTPUT_HANDLE))
			}
			size := viewport()
			fmt.Printf("terminal-stdout-%dx%d\n", size.X, size.Y)
			fmt.Fprintln(os.Stderr, "terminal-stderr")
			switch args[0] {
			case "console-write-input":
				type inputRecord struct {
					EventType uint16
					_         uint16
					Data      [16]byte
				}
				rec := inputRecord{EventType: 1}
				var written uint32
				ok, _, err := syscall.NewLazyDLL("kernel32.dll").NewProc("WriteConsoleInputW").Call(
					uintptr(win32.GetStdHandle(win32.STD_INPUT_HANDLE)),
					uintptr(unsafe.Pointer(&rec)),
					1,
					uintptr(unsafe.Pointer(&written)),
				)
				if ok == 0 || written != 1 {
					fmt.Fprintf(os.Stderr, "WriteConsoleInputW failed: ok=%d written=%d err=%v\n", ok, written, err)
					os.Exit(95)
				}
				fmt.Println("write-console-input-ok")
				os.Exit(29)
			case "console-read":
				scan := bufio.NewScanner(os.Stdin)
				for scan.Scan() {
					value := scan.Text()
					fmt.Printf("input=[%s]\n", value)
					if value == "exit" {
						os.Exit(29)
					}
				}
				os.Exit(97)
			case "console-size":
				exact := args[1]
				for range 500 {
					size = viewport()
					if fmt.Sprintf("%dx%d", size.X, size.Y) == exact {
						fmt.Println("resized-" + exact)
						os.Exit(29)
					}
					time.Sleep(20 * time.Millisecond)
				}
				os.Exit(98)
			case "console-volume":
				for i := range 8000 {
					fmt.Printf("console-output-%06d\n", i)
				}
				if len(args) > 1 {
					if err := os.WriteFile(os.ExpandEnv(args[1]), []byte("finished"), 0o600); err != nil {
						panic(err)
					}
				}
				fmt.Println("finished-volume")
				os.Exit(29)
			}
			os.Exit(29)
		case "close-stdin":
			_ = os.Stdin.Close()
			time.Sleep(100 * time.Millisecond)
			fmt.Fprintln(os.Stdout, "closed-input-output")
			fmt.Fprintln(os.Stderr, "closed-input-error")
			os.Exit(27)
		case "console-run", "console-run-check-mode", "console-run-check-mode-pipe", "console-run-check-mode-import-pipe", "console-run-check-mode-output-pipe":
			// Test runners may inherit Ctrl+C-disabled state from their launcher.
			// Establish the same state as an ordinary interactive shell, keeping
			// this wrapper alive while the application handles the console event.
			win32.SetConsoleCtrlHandler(0, false)
			handler := syscall.NewCallback(func(event uint32) uintptr {
				if event == win32.CTRL_C_EVENT || event == win32.CTRL_BREAK_EVENT {
					return 1
				}
				return 0
			})
			win32.SetConsoleCtrlHandler(handler, true)
			defer win32.SetConsoleCtrlHandler(handler, false)
			cmd := exec.Command(args[1], args[2:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			var originalMode win32.DWORD
			var originalOutputMode win32.DWORD
			inputHandle := win32.GetStdHandle(win32.STD_INPUT_HANDLE)
			if args[0] != "console-run" {
				// CreateProcess with a pseudoconsole can leave the wrapper's
				// standard handles unset. Open its actual console explicitly.
				input, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
				if err != nil {
					panic(err)
				}
				defer func() { _ = input.Close() }()
				output, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
				if err != nil {
					panic(err)
				}
				defer func() { _ = output.Close() }()
				cmd.Stdin, cmd.Stdout, cmd.Stderr = input, output, output
				inputHandle = win32.HANDLE(input.Fd())
			}
			if args[0] == "console-run-check-mode-pipe" || args[0] == "console-run-check-mode-import-pipe" {
				// Leave stdin blocked on a pipe while Ctrl+C still arrives from
				// the console. The writer stays open until the command exits.
				reader, writer, err := os.Pipe()
				if err != nil {
					panic(err)
				}
				defer func() { _ = reader.Close(); _ = writer.Close() }()
				// Stage one file, then stall before its payload arrives so that
				// cancellation has an open staged file and directory to clean up.
				name := "pending"
				if args[0] == "console-run-check-mode-import-pipe" {
					name = "app/pending"
				}
				if err := tar.NewWriter(writer).WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: 1024}); err != nil {
					panic(err)
				}
				cmd.Stdin = reader
			}
			if args[0] == "console-run-check-mode-output-pipe" {
				// Keep an unread stdout pipe open to exercise cancellation of a
				// synchronous write while console Ctrl+C remains available.
				reader, writer, err := os.Pipe()
				if err != nil {
					panic(err)
				}
				defer func() { _ = reader.Close(); _ = writer.Close() }()
				cmd.Stdout = writer
			}
			win32.GetConsoleMode(inputHandle, &originalMode)
			outputHandle := win32.GetStdHandle(win32.STD_OUTPUT_HANDLE)
			if output, ok := cmd.Stdout.(*os.File); ok {
				outputHandle = win32.HANDLE(output.Fd())
			}
			checkOutputMode := win32.GetConsoleMode(outputHandle, &originalOutputMode)
			commandErr := cmd.Run()
			if args[0] != "console-run" {
				var finalMode win32.DWORD
				if !win32.GetConsoleMode(inputHandle, &finalMode) || originalMode != finalMode {
					fmt.Fprintf(cmd.Stderr, "console mode changed: %#x -> %#x\n", originalMode, finalMode)
					os.Exit(91)
				}
				if checkOutputMode && (!win32.GetConsoleMode(outputHandle, &finalMode) || originalOutputMode != finalMode) {
					fmt.Fprintf(cmd.Stderr, "output console mode changed: %#x -> %#x\n", originalOutputMode, finalMode)
					os.Exit(92)
				}
			}
			if err := commandErr; err != nil {
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					win32.ExitProcess(uint32(exit.ExitCode()))
				}
				panic(err)
			}
			return
		case "state-hold":
			path := os.ExpandEnv(args[1])
			data, _ := os.ReadFile(path)
			count, _ := strconv.Atoi(string(data))
			count++
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				panic(err)
			}
			key, err := regkey.Create(win32.HKEY_CURRENT_USER, args[2])
			if err != nil {
				panic(err)
			}
			name := "Value"
			value, _ := key.GetString(name)
			registryCount := 0
			if value != nil {
				registryCount, _ = strconv.Atoi(*value)
			}
			registryCount++
			if err := key.SetString(&name, strconv.Itoa(registryCount)); err != nil {
				panic(err)
			}
			key.Close()
			fmt.Printf("state file=%d registry=%d\n", count, registryCount)
			if err := os.WriteFile(path, []byte(strconv.Itoa(count)), 0o644); err != nil {
				panic(err)
			}
			for {
				time.Sleep(time.Second)
			}
		case "signal-hold", "tree-hold", "heartbeat", "heartbeat-tree":
			signal := win32.HANDLE(0)
			var err error
			signal, err = win32.CreateEvent("", false, false)
			if err != nil {
				panic(err)
			}
			defer win32.CloseHandle(signal)
			var lastSignal atomic.Uint32
			handler := syscall.NewCallback(func(event uint32) uintptr {
				if event == win32.CTRL_BREAK_EVENT || event == win32.CTRL_C_EVENT {
					lastSignal.Store(event)
					win32.SetEvent(signal)
					return 1
				}
				return 0
			})
			if !win32.SetConsoleCtrlHandler(handler, true) {
				panic("SetConsoleCtrlHandler failed")
			}
			defer win32.SetConsoleCtrlHandler(handler, false)
			ready := os.ExpandEnv(args[1])
			if args[2] == "no-console" {
				win32.FreeConsole()
			}
			heartbeat := args[0] == "heartbeat" || args[0] == "heartbeat-tree"
			if args[0] == "tree-hold" || args[0] == "heartbeat-tree" {
				exe, err := os.Executable()
				if err != nil {
					panic(err)
				}
				childMode := "signal-hold"
				if heartbeat {
					childMode = "heartbeat"
				}
				child := exec.Command(exe, childMode, ready+".child", "ignore")
				// Server AppContainers cannot open NUL; reuse the stdin handle
				// supplied by the supervisor instead of os/exec's nil default.
				child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
				if err := child.Start(); err != nil {
					panic(err)
				}
			}
			if err := os.WriteFile(ready, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
				panic(err)
			}
			fmt.Printf("started %d\n", os.Getpid())
			var ticks *os.File
			wait := win32.INFINITE
			if heartbeat {
				ticks, err = os.OpenFile(ready+".ticks", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
				if err != nil {
					panic(err)
				}
				defer func() { _ = ticks.Close() }()
				wait = 20
			}
			for {
				if ticks != nil {
					if _, err := ticks.Write([]byte{'x'}); err != nil {
						panic(err)
					}
					fmt.Printf("tick %s\n", filepath.Base(ready))
				}
				result := win32.WaitForSingleObject(signal, wait)
				if result == win32.WAIT_TIMEOUT && heartbeat {
					continue
				}
				if result != win32.WAIT_OBJECT_0 {
					panic("signal wait failed")
				}
				fmt.Println("signal received")
				if err := os.WriteFile(ready+".signal", []byte(strconv.FormatUint(uint64(lastSignal.Load()), 10)), 0o644); err != nil {
					panic(err)
				}
				if args[2] == "exit" {
					return
				}
			}
		case "write-path":
			p := os.ExpandEnv(args[1])
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				panic(err)
			}
			if err := os.WriteFile(p, []byte(args[2]), 0o644); err != nil {
				panic(err)
			}
			return
		case "read-path":
			b, err := os.ReadFile(os.ExpandEnv(args[1]))
			if err != nil {
				panic(err)
			}
			fmt.Print(string(b))
			return
		case "hold-path":
			p := os.ExpandEnv(args[1])
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				panic(err)
			}
			if err := os.WriteFile(p, []byte("ready"), 0o644); err != nil {
				panic(err)
			}
			for {
				time.Sleep(100 * time.Millisecond)
				if err := os.WriteFile(p, []byte("ready"), 0o644); err != nil {
					panic(err)
				}
			}
		case "registry-write":
			key, err := regkey.Create(win32.HKEY_CURRENT_USER, args[1])
			if err != nil {
				panic(err)
			}
			defer key.Close()
			name := "Value"
			if err := key.SetString(&name, args[2]); err != nil {
				panic(err)
			}
			return
		case "registry-read":
			key, err := regkey.Open(win32.HKEY_CURRENT_USER, args[1], win32.KEY_READ)
			if err != nil || key == nil {
				os.Exit(3)
			}
			defer key.Close()
			v, err := key.GetString("Value")
			if err != nil || v == nil {
				os.Exit(3)
			}
			fmt.Print(*v)
			return
		case "env":
			for _, name := range args[1:] {
				value, ok := os.LookupEnv(name)
				fmt.Printf("%s=%s:%t\n", name, value, ok)
			}
			return
		case "exit":
			code, _ := strconv.Atoi(args[1])
			os.Exit(code)
		case "hold":
			if err := os.WriteFile(args[1], []byte("ready"), 0o644); err != nil {
				panic(err)
			}
			for {
				time.Sleep(time.Second)
			}
		case "write":
			if err := os.WriteFile(os.Getenv("HOME")+"\\saved.txt", []byte(args[1]), 0o644); err != nil {
				panic(err)
			}
			return
		case "read":
			data, err := os.ReadFile(os.Getenv("HOME") + "\\saved.txt")
			if err != nil {
				os.Exit(3)
			}
			fmt.Print(string(data))
			return
		case "stdin":
			data, err := io.ReadAll(os.Stdin)
			if err != nil || len(data) == 0 {
				os.Exit(4)
			}
			_, _ = os.Stdout.Write(data)
			return
		case "log", "log-exit":
			if len(args) > 1 {
				fmt.Fprintln(os.Stdout, args[1])
			}
			if len(args) > 2 {
				fmt.Fprintln(os.Stderr, args[2])
			}
			if args[0] == "log-exit" {
				code, _ := strconv.Atoi(args[3])
				os.Exit(code)
			}
			return
		case "lines":
			for _, line := range args[1:] {
				fmt.Fprintln(os.Stdout, line)
			}
			return
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(args)
}
