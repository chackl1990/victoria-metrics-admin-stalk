package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("vm-healthcheck-r5")
		return
	}
	if err := probe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// One fixed loopback endpoint. No DNS, TLS, redirects or connection pool.
func probe() error {
	deadline := time.Now().Add(3 * time.Second)
	conn, err := net.DialTimeout("tcp4", "127.0.0.1:8428", 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err = conn.Write([]byte("GET /health HTTP/1.1\r\nHost: 127.0.0.1:8428\r\nConnection: close\r\n\r\n")); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(conn, 1024)
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return err
	}
	fields := bytes.Fields(line)
	if len(fields) < 2 || (string(fields[0]) != "HTTP/1.1" && string(fields[0]) != "HTTP/1.0") || string(fields[1]) != "200" {
		return fmt.Errorf("unexpected health response %q", line)
	}
	for {
		line, err = reader.ReadSlice('\n')
		if err != nil {
			return err
		}
		if string(line) == "\r\n" || string(line) == "\n" {
			return nil
		}
	}
}
