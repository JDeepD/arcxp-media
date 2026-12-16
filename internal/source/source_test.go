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

func TestMultisiteWPNativeUploadsDoNotCollideInPool(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "multisite.ndjson")
	// 1-3: WP-native per-blog uploads (no remote_id) sharing relative path "2024/logo.jpg" across blogs 1, 2, 3.
	// 4-5: Distinct remote_ids with site-scoped URLs under sites/2/ and sites/3/.
	// 6-7: Shared Arc photo (same remote_id "ARC99") across blogs 2 and 3 MUST still deduplicate in pool/.
	lines := `{"blog_id":1,"site_slug":"root","attached_file":"2024/logo.jpg"}
{"blog_id":2,"site_slug":"pilot","attached_file":"2024/logo.jpg"}
{"blog_id":3,"site_slug":"sub3","attached_file":"sites/3/2024/logo.jpg"}
{"remote_id":"B2_BANNER","blog_id":2,"site_slug":"pilot","url":"https://pilot.example/wp-content/uploads/sites/2/2024/banner.jpg"}
{"remote_id":"B3_BANNER","blog_id":3,"site_slug":"sub3","url":"https://sub3.example/wp-content/uploads/sites/3/2024/banner.jpg"}
{"remote_id":"ARC99","blog_id":2,"site_slug":"pilot","attached_file":"sites/2/myorg/ARC99.JPG"}
{"remote_id":"ARC99","blog_id":3,"site_slug":"sub3","attached_file":"sites/3/myorg/ARC99.JPG"}
`
	if err := os.WriteFile(manifestPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := config.NewSiteRegistry([]config.Site{
		{BlogID: 1, Slug: "root", Name: "Root"},
		{BlogID: 2, Slug: "pilot", Name: "Pilot"},
		{BlogID: 3, Slug: "sub3", Name: "Sub 3"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}

	var items []store.SeedItem
	_, err = StreamManifest(ManifestOptions{
		Path:         manifestPath,
		ImageCDNBase: "https://cdn.example",
		Registry:     reg,
	}, func(batch []store.SeedItem) (store.SeedStats, error) {
		items = append(items, batch...)
		return store.SeedStats{AssetsInserted: len(batch), PlacementsNew: len(batch)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	if len(items) != 7 {
		t.Fatalf("expected 7 items, got %d", len(items))
	}

	// WP-native uploads on blogs 1, 2, 3 must have distinct remote_ids and pool_rels.
	if items[0].PoolRel != "2024/logo.jpg" || items[1].PoolRel != "sites/2/2024/logo.jpg" || items[2].PoolRel != "sites/3/2024/logo.jpg" {
		t.Fatalf("WP-native pool_rels collided: [0]=%q [1]=%q [2]=%q", items[0].PoolRel, items[1].PoolRel, items[2].PoolRel)
	}
	if items[0].RemoteID == items[1].RemoteID || items[1].RemoteID == items[2].RemoteID || items[0].RemoteID == items[2].RemoteID {
		t.Fatalf("WP-native remote_ids collided: [0]=%q [1]=%q [2]=%q", items[0].RemoteID, items[1].RemoteID, items[2].RemoteID)
	}

	// Site-scoped URLs with distinct remote_ids must keep distinct pool_rels.
	if items[3].PoolRel != "sites/2/2024/banner.jpg" || items[4].PoolRel != "sites/3/2024/banner.jpg" {
		t.Fatalf("site-scoped URL pool_rels collided: [3]=%q [4]=%q", items[3].PoolRel, items[4].PoolRel)
	}

	// Shared Arc photo with same remote_id across blogs 2 & 3 must still deduplicate to one pool_rel.
	if items[5].PoolRel != "myorg/ARC99.JPG" || items[6].PoolRel != "myorg/ARC99.JPG" {
		t.Fatalf("Arc shared photo did not deduplicate: [5]=%q [6]=%q", items[5].PoolRel, items[6].PoolRel)
	}
	if items[5].DestRel != "sites/2/myorg/ARC99.JPG" || items[6].DestRel != "sites/3/myorg/ARC99.JPG" {
		t.Fatalf("Arc shared photo dest_rels wrong: [5]=%q [6]=%q", items[5].DestRel, items[6].DestRel)
	}
}

func TestDateBoundsInclusiveEndOfDayAndTimestampNormalization(t *testing.T) {
	// Verify YYYY-MM-DD --to includes the entire day and normalizes mixed MySQL/RFC3339 formats.
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "dates.ndjson")
	lines := `{"remote_id":"D1","attached_file":"myorg/D1.jpg","rmt_modified":"2025-11-19 23:59:59"}
{"remote_id":"D2","attached_file":"myorg/D2.jpg","rmt_modified":"2025-11-20 12:30:00"}
{"remote_id":"D3","attached_file":"myorg/D3.jpg","rmt_modified":"2025-11-20T23:59:59Z"}
{"remote_id":"D4","attached_file":"myorg/D4.jpg","rmt_modified":"2025-11-21T00:00:00Z"}
{"remote_id":"D5","attached_file":"myorg/D5.jpg","rmt_modified":"2025-11-21T02:00:00+05:30"}
`
	if err := os.WriteFile(manifestPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []store.SeedItem
	_, err := StreamManifest(ManifestOptions{
		Path:         manifestPath,
		ImageCDNBase: "https://cdn.example",
		ModFrom:      "2025-11-20",
		ModTo:        "2025-11-20",
	}, func(batch []store.SeedItem) (store.SeedStats, error) {
		got = append(got, batch...)
		return store.SeedStats{AssetsInserted: len(batch), PlacementsNew: len(batch)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	// D2 (12:30 UTC), D3 (23:59:59 UTC), and D5 (2025-11-20T20:30:00Z in UTC!) must all match 2025-11-20;
	// D1 (Nov 19) and D4 (Nov 21 00:00Z) must be excluded.
	if len(got) != 3 {
		t.Fatalf("expected 3 matched rows on 2025-11-20, got %d: %+v", len(got), got)
	}
	if got[0].RemoteID != "D2" || got[0].RmtMod != "2025-11-20T12:30:00Z" {
		t.Errorf("D2 mismatch: %+v", got[0])
	}
	if got[1].RemoteID != "D3" || got[1].RmtMod != "2025-11-20T23:59:59Z" {
		t.Errorf("D3 mismatch: %+v", got[1])
	}
	if got[2].RemoteID != "D5" || got[2].RmtMod != "2025-11-20T20:30:00Z" {
		t.Errorf("D5 timezone normalization mismatch: %+v", got[2])
	}

	// Verify MySQL bound formatting expands --to YYYY-MM-DD to end of day.
	toT, ok, err := ParseDateBound("2025-11-20", true)
	if err != nil || !ok || formatMySQLBound(toT) != "2025-11-20 23:59:59.999999" {
		t.Fatalf("unexpected MySQL --to bound: t=%v ok=%v err=%v formatted=%q", toT, ok, err, formatMySQLBound(toT))
	}
	// Verify invalid date returns an error rather than silently mis-filtering.
	if _, _, err := ParseDateBound("not-a-date", false); err == nil {
		t.Fatalf("expected error for invalid date bound")
	}
}

func TestOpenMySQLTunnelRequiresSSHHost(t *testing.T) {
	_, err := OpenMySQL("user:pass@tcp(127.0.0.1:3306)/mydb", &SSHConfig{
		Host:     "   ",
		User:     "ops",
		Password: "secret",
	})
	if err == nil || !strings.Contains(err.Error(), "--ssh-host") {
		t.Fatalf("expected --ssh-host error when tunnel enabled with empty host, got: %v", err)
	}
}

func TestMySQLIdentifierValidation(t *testing.T) {
	if err := validateMySQLPrefix("wp_"); err != nil {
		t.Fatalf("expected valid prefix wp_, got %v", err)
	}
	if q, err := validateAndQuoteMySQLTable("wp_arcxp_migration_map_post"); err != nil || q != "`wp_arcxp_migration_map_post`" {
		t.Fatalf("unexpected quoted table: q=%q err=%v", q, err)
	}
	if q, err := validateAndQuoteMySQLTable("mydb.wp_arcxp_migration_map_post"); err != nil || q != "`mydb`.`wp_arcxp_migration_map_post`" {
		t.Fatalf("unexpected quoted db.table: q=%q err=%v", q, err)
	}

	bad := []string{
		"",
		"wp_; DROP TABLE wp_posts;--",
		"wp_`posts",
		"wp posts",
		"a.b.c",
		".wp_posts",
		"wp_posts.",
	}
	for _, b := range bad {
		if err := validateMySQLPrefix(b); err == nil {
			t.Errorf("validateMySQLPrefix(%q) = nil, want error", b)
		}
		if _, err := validateAndQuoteMySQLTable(b); err == nil {
			t.Errorf("validateAndQuoteMySQLTable(%q) = nil, want error", b)
		}
	}
}

func TestManifestOriginalFilePreNormalizedStub(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "prenorm.ndjson")
	line := `{"remote_id":"ARC_JFIF","blog_id":2,"site_slug":"mexico","wp_post_id":99,"attached_file":"metroworldnews/ARC_JFIF.jpg","original_file":"metroworldnews/ARC_JFIF.jfif"}` + "\n"
	if err := os.WriteFile(manifestPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []store.SeedItem
	_, err := StreamManifest(ManifestOptions{
		Path:         manifestPath,
		ImageCDNBase: "https://cdn.example",
	}, func(batch []store.SeedItem) (store.SeedStats, error) {
		got = append(got, batch...)
		return store.SeedStats{AssetsInserted: len(batch), PlacementsNew: len(batch)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 item, got %d", len(got))
	}
	if got[0].PoolRel != "metroworldnews/ARC_JFIF.jfif" {
		t.Errorf("PoolRel = %q, want metroworldnews/ARC_JFIF.jfif", got[0].PoolRel)
	}
	if got[0].URL != "https://cdn.example/metroworldnews/ARC_JFIF.jfif" {
		t.Errorf("URL = %q, want https://cdn.example/metroworldnews/ARC_JFIF.jfif", got[0].URL)
	}
	if got[0].DestRel != "sites/2/metroworldnews/ARC_JFIF.jpg" {
		t.Errorf("DestRel = %q, want sites/2/metroworldnews/ARC_JFIF.jpg", got[0].DestRel)
	}
}
