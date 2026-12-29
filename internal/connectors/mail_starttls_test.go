package connectors

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func newSelfSignedTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
}

func TestIMAPClient_STARTTLS_RefusalRejectionAndHandshakeUpgrade(t *testing.T) {
	ctx := context.Background()

	t.Run("refuses server that does not advertise STARTTLS", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "* OK ready\r\n")
			r := bufio.NewReader(conn)
			line, _ := r.ReadString('\n')
			tag := strings.Fields(line)[0]
			fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n%s OK done\r\n", tag)
		}()
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		_, err = imapDial(ctx, transportConfig{Host: host, Port: port, TLSMode: "starttls"})
		if err == nil || !strings.Contains(err.Error(), "does not advertise STARTTLS") {
			t.Fatalf("err = %v, want does not advertise STARTTLS", err)
		}
	})

	t.Run("rejects when STARTTLS command returns NO", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "* OK ready\r\n")
			r := bufio.NewReader(conn)
			line, _ := r.ReadString('\n')
			tag := strings.Fields(line)[0]
			fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 STARTTLS\r\n%s OK done\r\n", tag)
			line, _ = r.ReadString('\n')
			tag = strings.Fields(line)[0]
			fmt.Fprintf(conn, "%s NO TLS disabled\r\n", tag)
		}()
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		_, err = imapDial(ctx, transportConfig{Host: host, Port: port, TLSMode: "starttls"})
		if err == nil || !strings.Contains(err.Error(), "STARTTLS rejected") {
			t.Fatalf("err = %v, want STARTTLS rejected", err)
		}
	})

	t.Run("refuses BYE greeting", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "* BYE go away\r\n")
		}()
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		_, err = imapDial(ctx, transportConfig{Host: host, Port: port, TLSMode: "none"})
		if err == nil || !strings.Contains(err.Error(), "refused the connection") {
			t.Fatalf("err = %v, want refused the connection", err)
		}
	})

	t.Run("upgrades plaintext session via STARTTLS and runs LOGIN fallback over TLS", func(t *testing.T) {
		serverTLS := newSelfSignedTLSConfig(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var sawTLSLogin bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "* OK ready\r\n")
			r := bufio.NewReader(conn)
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			// Advertise STARTTLS without AUTH=PLAIN so client must use LOGIN fallback after upgrade.
			fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 STARTTLS\r\n%s OK cap\r\n", tag)
			line, err = r.ReadString('\n')
			if err != nil {
				return
			}
			tag = strings.Fields(line)[0]
			fmt.Fprintf(conn, "%s OK begin TLS\r\n", tag)

			tlsConn := tls.Server(conn, serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			tr := bufio.NewReader(tlsConn)
			line, err = tr.ReadString('\n')
			if err != nil {
				return
			}
			tag = strings.Fields(line)[0]
			fmt.Fprintf(tlsConn, "* CAPABILITY IMAP4rev1\r\n%s OK cap2\r\n", tag)
			line, err = tr.ReadString('\n')
			if err != nil {
				return
			}
			if strings.Contains(line, "LOGIN alice s3cr3t") {
				sawTLSLogin = true
			}
			tag = strings.Fields(line)[0]
			fmt.Fprintf(tlsConn, "%s OK logged in\r\n", tag)
		}()

		rawConn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c := &imapClient{
			conn: rawConn,
			r:    bufio.NewReader(rawConn),
			w:    bufio.NewWriter(rawConn),
			tlsConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		}
		defer c.conn.Close()
		if _, err := c.readLine(); err != nil {
			t.Fatalf("read greeting: %v", err)
		}
		if err := c.startTLS("127.0.0.1"); err != nil {
			t.Fatalf("startTLS: %v", err)
		}
		if err := c.imapLogin("alice", "s3cr3t"); err != nil {
			t.Fatalf("imapLogin over TLS: %v", err)
		}
		<-done
		if !sawTLSLogin {
			t.Fatal("expected IMAP LOGIN fallback over upgraded TLS connection")
		}
	})

	t.Run("fails TLS handshake when server cert is untrusted", func(t *testing.T) {
		serverTLS := newSelfSignedTLSConfig(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "* OK ready\r\n")
			r := bufio.NewReader(conn)
			line, _ := r.ReadString('\n')
			tag := strings.Fields(line)[0]
			fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 STARTTLS\r\n%s OK cap\r\n", tag)
			line, _ = r.ReadString('\n')
			tag = strings.Fields(line)[0]
			fmt.Fprintf(conn, "%s OK go\r\n", tag)
			_ = tls.Server(conn, serverTLS).Handshake()
		}()

		rawConn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c := &imapClient{conn: rawConn, r: bufio.NewReader(rawConn), w: bufio.NewWriter(rawConn)}
		defer c.conn.Close()
		if _, err := c.readLine(); err != nil {
			t.Fatal(err)
		}
		if err := c.startTLS("127.0.0.1"); err == nil || !strings.Contains(err.Error(), "STARTTLS handshake") {
			t.Fatalf("untrusted cert err = %v, want STARTTLS handshake error", err)
		}
	})

	t.Run("imapLogin rejects failed AUTH=PLAIN and failed LOGIN", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for i := 0; i < 2; i++ {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				line, _ := r.ReadString('\n')
				tag := strings.Fields(line)[0]
				if i == 0 {
					fmt.Fprintf(w, "* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n%s OK\r\n", tag)
					w.Flush()
					line, _ = r.ReadString('\n')
					tag = strings.Fields(line)[0]
					fmt.Fprintf(w, "%s NO bad creds\r\n", tag)
					w.Flush()
				} else {
					fmt.Fprintf(w, "* CAPABILITY IMAP4rev1\r\n%s OK\r\n", tag)
					w.Flush()
					line, _ = r.ReadString('\n')
					tag = strings.Fields(line)[0]
					fmt.Fprintf(w, "%s NO login denied\r\n", tag)
					w.Flush()
				}
				conn.Close()
			}
		}()

		for i, want := range []string{"imap authenticate failed", "imap login failed"} {
			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			c := &imapClient{conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn)}
			err = c.imapLogin("alice", "wrong")
			c.conn.Close()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("case %d err = %v, want %q", i, err, want)
			}
		}
	})
}

func TestPOP3Client_STLS_RefusalRejectionHandshakeAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects STLS when server replies -ERR", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "+OK ready\r\n")
			r := bufio.NewReader(conn)
			_, _ = r.ReadString('\n')
			fmt.Fprintf(conn, "-ERR STLS not supported\r\n")
		}()
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		_, err = pop3Dial(ctx, transportConfig{Host: host, Port: port, TLSMode: "starttls"})
		if err == nil || !strings.Contains(err.Error(), "STLS rejected") {
			t.Fatalf("err = %v, want STLS rejected", err)
		}
	})

	t.Run("rejects -ERR greeting", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "-ERR busy\r\n")
		}()
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		_, err = pop3Dial(ctx, transportConfig{Host: host, Port: port, TLSMode: "none"})
		if err == nil || !strings.Contains(err.Error(), "pop3 greeting") {
			t.Fatalf("err = %v, want pop3 greeting", err)
		}
	})

	t.Run("upgrades plaintext session via STLS and runs login over TLS", func(t *testing.T) {
		serverTLS := newSelfSignedTLSConfig(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var sawLogin bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "+OK ready\r\n")
			r := bufio.NewReader(conn)
			line, _ := r.ReadString('\n')
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "STLS") {
				fmt.Fprintf(conn, "+OK begin TLS\r\n")
			}
			tlsConn := tls.Server(conn, serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			tr := bufio.NewReader(tlsConn)
			line, _ = tr.ReadString('\n')
			if strings.HasPrefix(line, "USER bob") {
				fmt.Fprintf(tlsConn, "+OK user\r\n")
			}
			line, _ = tr.ReadString('\n')
			if strings.HasPrefix(line, "PASS pw") {
				sawLogin = true
				fmt.Fprintf(tlsConn, "+OK pass\r\n")
			}
		}()

		rawConn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c := &pop3Client{
			conn:      rawConn,
			r:         bufio.NewReader(rawConn),
			w:         bufio.NewWriter(rawConn),
			tlsConfig: &tls.Config{InsecureSkipVerify: true},
		}
		defer c.conn.Close()
		if err := c.readOK(); err != nil {
			t.Fatalf("read greeting: %v", err)
		}
		if err := c.startTLS("127.0.0.1"); err != nil {
			t.Fatalf("pop3 startTLS: %v", err)
		}
		if err := c.pop3Login("bob", "pw"); err != nil {
			t.Fatalf("pop3Login over TLS: %v", err)
		}
		<-done
		if !sawLogin {
			t.Fatal("expected POP3 login over upgraded TLS connection")
		}
	})

	t.Run("fails STLS handshake on untrusted cert and handles protocol errors", func(t *testing.T) {
		serverTLS := newSelfSignedTLSConfig(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "+OK ready\r\n")
			r := bufio.NewReader(conn)
			_, _ = r.ReadString('\n')
			fmt.Fprintf(conn, "+OK go\r\n")
			_ = tls.Server(conn, serverTLS).Handshake()
		}()
		rawConn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c := &pop3Client{conn: rawConn, r: bufio.NewReader(rawConn), w: bufio.NewWriter(rawConn)}
		_ = c.readOK()
		err = c.startTLS("127.0.0.1")
		c.conn.Close()
		if err == nil || !strings.Contains(err.Error(), "STLS handshake") {
			t.Fatalf("untrusted cert err = %v, want STLS handshake", err)
		}

		// Protocol error responses on USER/PASS/UIDL/RETR + dot-unstuffing.
		cConn, sConn := net.Pipe()
		defer cConn.Close()
		defer sConn.Close()
		go func() {
			r := bufio.NewReader(sConn)
			w := bufio.NewWriter(sConn)
			// USER fail
			_, _ = r.ReadString('\n')
			fmt.Fprintf(w, "-ERR bad user\r\n")
			w.Flush()
			// USER ok, PASS fail
			_, _ = r.ReadString('\n')
			fmt.Fprintf(w, "+OK\r\n")
			w.Flush()
			_, _ = r.ReadString('\n')
			fmt.Fprintf(w, "-ERR bad pass\r\n")
			w.Flush()
			// UIDL ok with malformed line skipped
			_, _ = r.ReadString('\n')
			fmt.Fprintf(w, "+OK\r\n1 u1\r\nnot-a-valid-entry\r\nx badnum\r\n.\r\n")
			w.Flush()
			// RETR -ERR
			_, _ = r.ReadString('\n')
			fmt.Fprintf(w, "-ERR missing\r\n")
			w.Flush()
			// RETR dot-unstuffed body
			_, _ = r.ReadString('\n')
			fmt.Fprintf(w, "+OK\r\nline1\r\n..dotline\r\n.\r\n")
			w.Flush()
		}()
		pc := &pop3Client{conn: cConn, r: bufio.NewReader(cConn), w: bufio.NewWriter(cConn)}
		if err := pc.pop3Login("u", "p"); err == nil || !strings.Contains(err.Error(), "pop3 USER") {
			t.Fatalf("USER err = %v", err)
		}
		if err := pc.pop3Login("u", "p"); err == nil || !strings.Contains(err.Error(), "pop3 PASS") {
			t.Fatalf("PASS err = %v", err)
		}
		entries, err := pc.pop3UIDL()
		if err != nil || len(entries) != 1 || entries[0].UIDL != "u1" {
			t.Fatalf("pop3UIDL = (%+v, %v), want 1 entry", entries, err)
		}
		if _, err := pc.pop3Retr(1); err == nil || !strings.Contains(err.Error(), "pop3 RETR") {
			t.Fatalf("RETR err = %v", err)
		}
		raw, err := pc.pop3Retr(2)
		if err != nil || !strings.Contains(string(raw), "\n.dotline") {
			t.Fatalf("RETR dot-unstuff = (%q, %v)", string(raw), err)
		}
	})
}
