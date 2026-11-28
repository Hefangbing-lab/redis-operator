package redis

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseInfo(t *testing.T) {
	payload := "# Replication\r\n" +
		"role:master\r\n" +
		"connected_slaves:1\r\n" +
		"slave0:ip=10.244.0.7,port=6379,state=online,offset=0,lag=0\r\n"

	info := ParseInfo(payload)

	if info["role"] != "master" {
		t.Errorf("role = %q, want master", info["role"])
	}
	if info["connected_slaves"] != "1" {
		t.Errorf("connected_slaves = %q, want 1", info["connected_slaves"])
	}
	if !strings.Contains(info["slave0"], "state=online") {
		t.Errorf("slave0 = %q, want it to contain state=online", info["slave0"])
	}
	if _, ok := info["# Replication"]; ok {
		t.Error("the comment line should not be part of the result")
	}
}

func TestDoReadsABulkString(t *testing.T) {
	clientConn, serverConn := net.Pipe()

	go func() {
		defer func() {
			_ = serverConn.Close()
		}()

		buf := make([]byte, 128)
		_, _ = serverConn.Read(buf)
		_, _ = serverConn.Write([]byte("$5\r\nhello\r\n"))
	}()

	client := &Client{
		conn:    clientConn,
		reader:  bufio.NewReader(clientConn),
		timeout: 2 * time.Second,
	}

	got, err := client.Do("INFO", "replication")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if got != "hello" {
		t.Errorf("reply = %q, want hello", got)
	}

	_ = client.Close()
}

func TestDoReportsAnErrorReply(t *testing.T) {
	clientConn, serverConn := net.Pipe()

	go func() {
		defer func() {
			_ = serverConn.Close()
		}()

		buf := make([]byte, 128)
		_, _ = serverConn.Read(buf)
		_, _ = serverConn.Write([]byte("-ERR unknown command\r\n"))
	}()

	client := &Client{
		conn:    clientConn,
		reader:  bufio.NewReader(clientConn),
		timeout: 2 * time.Second,
	}

	if _, err := client.Do("NOPE"); err == nil {
		t.Fatal("an error reply has to be reported as an error")
	}

	_ = client.Close()
}
