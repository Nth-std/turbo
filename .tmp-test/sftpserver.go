// sftpserver is a test double: minimal SFTP server (password auth) for
// exercising turbo's sftp:// engine locally.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"net"
	"os"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:2222", "listen address")
	user := flag.String("u", "turbo", "username")
	pass := flag.String("p", "test", "password")
	flag.Parse()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	signer, _ := ssh.NewSignerFromKey(priv)
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil // test double: accept any key
		},
		PasswordCallback: func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if conn.User() == *user && string(password) == *pass {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("auth rejected")
		},
	}
	config.AddHostKey(signer)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("sftp test server on %s (user %s)\n", *addr, *user)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go handle(c, config)
	}
}

func handle(c net.Conn, config *ssh.ServerConfig) {
	sconn, chans, reqs, err := ssh.NewServerConn(c, config)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			newCh.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, chReqs, _ := newCh.Accept()
		go func(ch ssh.Channel, in <-chan *ssh.Request) {
			for req := range in {
				if req.Type == "subsystem" {
					req.Reply(true, nil)
					server, serr := sftp.NewServer(ch)
					if serr == nil {
						server.Serve()
					}
					ch.Close()
					return
				}
				req.Reply(false, nil)
				ch.Close()
				return
			}
		}(ch, chReqs)
	}
}
