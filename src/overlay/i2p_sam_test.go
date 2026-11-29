package overlay

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestI2PAddressDerivesFromDestinationCertificate(t *testing.T) {
	key := make([]byte, 478)
	binary.BigEndian.PutUint16(key[385:387], 91)
	priv := "PRIV=" + encodeI2PBase64(key)
	address, err := I2PAddress(priv)
	if err != nil {
		t.Fatal(err)
	}
	if len(address) != 60 || !strings.HasSuffix(address, ".b32.i2p") {
		t.Fatalf("unexpected address %q", address)
	}
	if address != "cojyi6iahc252z6hdluus4mbcg64weitl33pmrygan34tmydfoia.b32.i2p" {
		t.Fatalf("destination vector address = %q", address)
	}
}

func TestStartSAMSiteInvalidKeyDoesNotRegenerateDestination(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	key := make([]byte, 478)
	binary.BigEndian.PutUint16(key[385:387], 91)
	keyText := "PRIV=" + encodeI2PBase64(key) + "\n"
	keyPath := filepath.Join(t.TempDir(), "site", "site-keys.dat")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(keyText), 0600); err != nil {
		t.Fatal(err)
	}
	serverErr := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer func() { _ = conn.Close() }()
		reader := bufio.NewReader(conn)
		_, acceptErr = reader.ReadString('\n')
		if acceptErr == nil {
			_, acceptErr = fmt.Fprintln(conn, "HELLO REPLY RESULT=OK VERSION=3.3")
		}
		var command string
		if acceptErr == nil {
			command, acceptErr = reader.ReadString('\n')
		}
		if acceptErr == nil && !strings.Contains(command, "DESTINATION="+strings.TrimPrefix(strings.TrimSpace(keyText), "PRIV=")) {
			acceptErr = fmt.Errorf("SESSION CREATE did not use the stored destination key")
		}
		if acceptErr == nil {
			_, acceptErr = fmt.Fprintln(conn, "SESSION STATUS RESULT=INVALID_KEY")
		}
		serverErr <- acceptErr
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = StartSAMSite(ctx, listener.Addr().String(), keyPath, 24567, 7, 3, 3, 5, 5, time.Second)
	if err == nil || !strings.Contains(err.Error(), "INVALID_KEY") {
		t.Fatalf("invalid stored key error = %v", err)
	}
	if strings.Contains(err.Error(), "PRIV=") || strings.Contains(err.Error(), strings.TrimSpace(keyText)) {
		t.Fatal("SAM error exposed the private destination key")
	}
	if serverErr := <-serverErr; serverErr != nil {
		t.Fatal(serverErr)
	}
	data, readErr := os.ReadFile(keyPath)
	if readErr != nil || string(data) != keyText {
		t.Fatalf("stored key changed after INVALID_KEY: %v", readErr)
	}
}

func TestStartSAMSitePersistsBeforeSlowSessionAndReusesAddress(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	key := make([]byte, 478)
	binary.BigEndian.PutUint16(key[385:387], 91)
	priv := "PRIV=" + encodeI2PBase64(key)
	keyPath := filepath.Join(t.TempDir(), "site", "site-keys.dat")
	serverErr := make(chan error, 1)
	go func() {
		serve := func(wantGenerate bool, delay time.Duration) error {
			if wantGenerate {
				generateConn, err := listener.Accept()
				if err != nil {
					return err
				}
				generateReader := bufio.NewReader(generateConn)
				_, acceptErr := generateReader.ReadString('\n')
				if acceptErr == nil {
					_, acceptErr = fmt.Fprintln(generateConn, "HELLO REPLY RESULT=OK VERSION=3.3")
				}
				var command string
				if acceptErr == nil {
					command, acceptErr = generateReader.ReadString('\n')
				}
				if acceptErr == nil && !strings.HasPrefix(command, "DEST GENERATE ") {
					acceptErr = fmt.Errorf("expected DEST GENERATE, got %q", command)
				}
				if acceptErr == nil {
					_, acceptErr = fmt.Fprintf(generateConn, "DEST REPLY RESULT=OK PUB=public %s\n", priv)
				}
				_ = generateConn.Close()
				if acceptErr != nil {
					return acceptErr
				}
			}
			control, acceptErr := listener.Accept()
			if acceptErr != nil {
				return acceptErr
			}
			defer func() { _ = control.Close() }()
			reader := bufio.NewReader(control)
			if _, acceptErr = reader.ReadString('\n'); acceptErr == nil {
				_, acceptErr = fmt.Fprintln(control, "HELLO REPLY RESULT=OK VERSION=3.3")
			}
			var session string
			if acceptErr == nil {
				session, acceptErr = reader.ReadString('\n')
			}
			if acceptErr == nil && (!strings.HasPrefix(session, "SESSION CREATE ") || !strings.Contains(session, "DESTINATION="+strings.TrimPrefix(priv, "PRIV="))) {
				acceptErr = fmt.Errorf("unexpected session command %q", session)
			}
			if acceptErr == nil {
				data, readErr := os.ReadFile(keyPath)
				if readErr != nil || string(data) != priv+"\n" {
					acceptErr = fmt.Errorf("destination key was not persisted before SESSION CREATE: %v", readErr)
				}
			}
			if acceptErr == nil && delay > 0 {
				time.Sleep(delay)
			}
			if acceptErr == nil {
				_, acceptErr = fmt.Fprintln(control, "SESSION STATUS RESULT=OK")
			}
			return acceptErr
		}
		forward := func() error {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return acceptErr
			}
			defer func() { _ = conn.Close() }()
			reader := bufio.NewReader(conn)
			if _, acceptErr = reader.ReadString('\n'); acceptErr == nil {
				_, acceptErr = fmt.Fprintln(conn, "HELLO REPLY RESULT=OK VERSION=3.3")
			}
			var command string
			if acceptErr == nil {
				command, acceptErr = reader.ReadString('\n')
			}
			if acceptErr == nil && (!strings.HasPrefix(command, "STREAM FORWARD ") || !strings.Contains(command, "SILENT=true")) {
				acceptErr = fmt.Errorf("unexpected forwarding command %q", command)
			}
			if acceptErr == nil {
				_, acceptErr = fmt.Fprintln(conn, "STREAM STATUS RESULT=OK")
			}
			return acceptErr
		}
		if err := serve(true, 60*time.Second); err != nil {
			serverErr <- err
			return
		}
		if err := forward(); err != nil {
			serverErr <- err
			return
		}
		if err := serve(false, 0); err != nil {
			serverErr <- err
			return
		}
		serverErr <- forward()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	first, err := StartSAMSite(ctx, listener.Addr().String(), keyPath, 24567, 7, 3, 3, 5, 5, 65*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	firstAddress := first.Address
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := StartSAMSite(ctx, listener.Addr().String(), keyPath, 24567, 7, 3, 3, 5, 5, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if second.Address != firstAddress {
		t.Fatalf("reused destination address %q, want %q", second.Address, firstAddress)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestStartSAMSiteRetriesDuplicatedSessionID(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	key := make([]byte, 478)
	binary.BigEndian.PutUint16(key[385:387], 91)
	keyPath := filepath.Join(t.TempDir(), "site", "site-keys.dat")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("PRIV="+encodeI2PBase64(key)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	serverErr := make(chan error, 1)
	go func() {
		control, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		reader := bufio.NewReader(control)
		if _, err = reader.ReadString('\n'); err == nil {
			_, err = fmt.Fprintln(control, "HELLO REPLY RESULT=OK VERSION=3.3")
		}
		var firstID, retryID string
		if err == nil {
			var command string
			command, err = reader.ReadString('\n')
			firstID = sessionIDFromCommand(command)
		}
		if err == nil {
			_, err = fmt.Fprintln(control, "SESSION STATUS RESULT=DUPLICATED_ID")
		}
		if err == nil {
			var command string
			command, err = reader.ReadString('\n')
			retryID = sessionIDFromCommand(command)
			if retryID != firstID+"-1" {
				err = fmt.Errorf("retry ID %q did not extend %q", retryID, firstID)
			}
		}
		if err == nil {
			_, err = fmt.Fprintln(control, "SESSION STATUS RESULT=OK")
		}
		forward, acceptErr := listener.Accept()
		if err == nil {
			err = acceptErr
		}
		if err == nil {
			forwardReader := bufio.NewReader(forward)
			_, err = forwardReader.ReadString('\n')
			if err == nil {
				_, err = fmt.Fprintln(forward, "HELLO REPLY RESULT=OK VERSION=3.3")
			}
			var command string
			if err == nil {
				command, err = forwardReader.ReadString('\n')
			}
			if err == nil && (!strings.Contains(command, "STREAM FORWARD ID="+retryID+" ") || !strings.Contains(command, "SILENT=true")) {
				err = fmt.Errorf("unexpected forward command %q", command)
			}
			if err == nil {
				_, err = fmt.Fprintln(forward, "STREAM STATUS RESULT=OK")
			}
			_ = forward.Close()
		}
		_ = control.Close()
		serverErr <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	site, err := StartSAMSite(ctx, listener.Addr().String(), keyPath, 24567, 7, 3, 3, 5, 5, 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := site.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func sessionIDFromCommand(command string) string {
	for _, field := range strings.Fields(command) {
		if strings.HasPrefix(field, "ID=") {
			return strings.TrimPrefix(field, "ID=")
		}
	}
	return ""
}

func TestI2PBase64AlphabetRoundTrip(t *testing.T) {
	value := []byte{0xfb, 0xff, 0xfa, 0xef}
	encoded := encodeI2PBase64(value)
	if !strings.ContainsAny(encoded, "-~") {
		t.Fatalf("encoded key did not use I2P alphabet: %q", encoded)
	}
	decoded, err := decodeI2PBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != string(value) {
		t.Fatalf("round trip mismatch: %v != %v", decoded, value)
	}
}

func TestI2PAddressRejectsMalformedKeys(t *testing.T) {
	for _, value := range []string{"", "PRIVATE=abc", "PRIV=%%%", "PRIV=AAAA"} {
		if _, err := I2PAddress(value); err == nil {
			t.Errorf("expected malformed key %q to fail", value)
		}
	}
}
