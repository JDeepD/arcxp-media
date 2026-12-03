package source

import (
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func TestStreamManifestSingleSiteAndMultisite(t *testing.T) {
	dir := t.TempDir()
	gzPath := filepath.Join(dir, "stubs.ndjson.gz")

	f, err := os.Create(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	lines := `{"remote_id":"IMG1","site_slug":"pilot","wp_post_id":10,"attached_file":"myorg/IMG1.JPG","rmt_modified":"2025-05-01T00:00:00Z"}
{"remote_id":"IMG1","wp_post_id":20,"attached_file":"myorg/IMG1.JPG","rmt_modified":"2025-05-01T00:00:00Z"}
{"remote_id":"IMG2","blog_id":3,"wp_post_id":30,"attached_file":"myorg/IMG2.jfif","rmt_modified":"2024-01-01T00:00:00Z"}
`
	if _, err := gw.Write([]byte(lines)); err != nil {
		t.Fatal(err)
	}
	_ = gw.Close()
	_ = f.Close()

	reg, err := config.NewSiteRegistry([]config.Site{
		{BlogID: 1, Slug: "main", Name: "Main"},
		{BlogID: 2, Slug: "pilot", Name: "Pilot"},
		{BlogID: 3, Slug: "sub3", Name: "Sub 3"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}

	var got []store.SeedItem
	sum, err := StreamManifest(ManifestOptions{
		Path:         gzPath,
		ImageCDNBase: "https://cloudfront-us-east-1.images.arcpublishing.com",
		Registry:     reg,
		AllowedBlogs: map[int]bool{1: true, 2: true, 3: true},
	}, func(items []store.SeedItem) (store.SeedStats, error) {
		got = append(got, items...)
		return store.SeedStats{AssetsInserted: len(items), PlacementsNew: len(items)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	if sum.LinesRead != 3 || sum.RowsMatched != 3 || sum.RowsSkipped != 0 {
		t.Fatalf("unexpected manifest summary: %+v", sum)
	}
	if got[0].BlogID != 2 || got[0].DestRel != "sites/2/myorg/IMG1.JPG" {
		t.Fatalf("unexpected row 0: %+v", got[0])
	}
	// Row 1 omitted blog_id and site_slug -> defaulted to blog 1 ("main").
	if got[1].BlogID != 1 || got[1].SiteSlug != "main" || got[1].DestRel != "myorg/IMG1.JPG" {
		t.Fatalf("unexpected single-site default row 1: %+v", got[1])
	}
	if got[0].URL != "https://cloudfront-us-east-1.images.arcpublishing.com/myorg/IMG1.JPG" {
		t.Fatalf("unexpected derived URL: %s", got[0].URL)
	}
	if got[2].DestRel != "sites/3/myorg/IMG2.jfif" {
		t.Fatalf("expected non-normalized .jfif extension, got %q", got[2].DestRel)
	}
}

func TestDialSSHHostKeyVerification(t *testing.T) {
	// Generate server host key and an alternate (MITM) key.
	_, srvPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvSigner, err := ssh.NewSignerFromKey(srvPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := ssh.NewSignerFromKey(otherPriv)
	if err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if conn.User() == "testuser" && string(pass) == "secret" {
				return nil, nil
			}
			return nil, os.ErrPermission
		},
	}
	srvCfg.AddHostKey(srvSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				go func() {
					for ch := range chans {
						_ = ch.Reject(ssh.UnknownChannelType, "unused")
					}
				}()
				_ = sc.Wait()
			}(conn)
		}
	}()

	addr := ln.Addr().String()
	dir := t.TempDir()

	// 1. Valid known_hosts entry -> succeeds.
	validKH := filepath.Join(dir, "known_hosts_valid")
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, srvSigner.PublicKey()) + "\n"
	if err := os.WriteFile(validKH, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	cl, err := dialSSH(&SSHConfig{
		Host:           addr,
		User:           "testuser",
		Password:       "secret",
		KnownHostsPath: validKH,
	})
	if err != nil {
		t.Fatalf("expected valid known_hosts dial to succeed, got: %v", err)
	}
	_ = cl.Close()

	// 2. Mismatched host key in known_hosts (MITM) -> rejected.
	wrongKH := filepath.Join(dir, "known_hosts_wrong")
	wrongLine := knownhosts.Line([]string{knownhosts.Normalize(addr)}, otherSigner.PublicKey()) + "\n"
	if err := os.WriteFile(wrongKH, []byte(wrongLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if cl2, err := dialSSH(&SSHConfig{
		Host:           addr,
		User:           "testuser",
		Password:       "secret",
		KnownHostsPath: wrongKH,
	}); err == nil {
		_ = cl2.Close()
		t.Fatalf("expected mismatched host key to fail")
	}

	// 3. Missing known_hosts file with default secure mode -> rejected.
	if cl3, err := dialSSH(&SSHConfig{
		Host:           addr,
		User:           "testuser",
		Password:       "secret",
		KnownHostsPath: filepath.Join(dir, "does_not_exist"),
	}); err == nil {
		_ = cl3.Close()
		t.Fatalf("expected missing known_hosts to fail")
	} else if !strings.Contains(err.Error(), "known_hosts") {
		t.Fatalf("expected helpful known_hosts error, got: %v", err)
	}

	// 4. Explicit opt-in InsecureIgnoreHostKey -> succeeds even without known_hosts.
	cl4, err := dialSSH(&SSHConfig{
		Host:                  addr,
		User:                  "testuser",
		Password:              "secret",
		KnownHostsPath:        filepath.Join(dir, "does_not_exist"),
		InsecureIgnoreHostKey: true,
	})
	if err != nil {
		t.Fatalf("expected explicit InsecureIgnoreHostKey to succeed, got: %v", err)
	}
	_ = cl4.Close()
}
