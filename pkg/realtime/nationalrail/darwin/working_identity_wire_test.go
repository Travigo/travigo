package darwin

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestDarwinIdentityBothFormatsResolveTheSameDatedRun(t *testing.T) {
	identity := darwinWorkingIdentity{WorkingRun: realtimestore.WorkingRun{Ref: "journey", Date: "2026-12-16"}, RID: "run", UID: "P00001"}
	now := time.Date(2026, 12, 16, 10, 40, 2, 1234567, time.UTC)
	for _, binary := range []bool{false, true} {
		raw, err := identityFixture(identity, binary)
		if err != nil || strings.HasPrefix(string(raw), darwinIdentityHeader) != binary {
			t.Fatalf("encode binary=%t: %q, %v", binary, raw, err)
		}
		value := now.Format(darwinTimestampLayout) + string(raw)
		got := decodeDarwinWorkingIdentity(value, identity.RID)
		if got.run != identity.WorkingRun || !got.version.Equal(now) {
			t.Fatalf("resolved binary=%t: %+v", binary, got)
		}
		if wrong := decodeDarwinWorkingIdentity(value, "unrelated"); wrong.run.Ref != "" {
			t.Fatalf("decoded an identity belonging to another RID: %+v", wrong)
		}
	}
	unsupported := now.Format(darwinTimestampLayout) + darwinIdentityFamily + "\x02"
	if got := decodeDarwinWorkingIdentity(unsupported, identity.RID); got.run.Ref != "" {
		t.Fatalf("accepted an unknown identity wire version: %+v", got)
	}
}

func setupWireRedis(t *testing.T) *redis.Client {
	t.Helper()
	binary := os.Getenv("TRAVIGO_TEST_REDIS_SERVER")
	if binary == "" {
		t.Skip("real Redis binary required for mixed cjson/cmsgpack comparison; set TRAVIGO_TEST_REDIS_SERVER")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	cmd := exec.Command(binary, "--bind", "127.0.0.1", "--port", strconv.Itoa(port), "--save", "", "--appendonly", "no", "--dir", t.TempDir())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for deadline := time.Now().Add(5 * time.Second); ; {
		conn, err := net.DialTimeout("tcp4", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("isolated Redis did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := redis.NewClient(&redis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestDarwinIdentityMixedWirePreservesNewerWinsAndProjection(t *testing.T) {
	client := setupWireRedis(t)
	ctx := t.Context()
	identity := darwinWorkingIdentity{WorkingRun: realtimestore.WorkingRun{Ref: "first", Date: "2026-12-16"}, RID: "run", UID: "P00001"}
	key := darwinRIDIdentityKey(identity.RID)
	now := time.Now().UTC()
	save := func(value darwinWorkingIdentity, binary bool, at time.Time, ttl int, want int) {
		t.Helper()
		raw, err := identityFixture(value, binary)
		if err != nil {
			t.Fatal(err)
		}
		got, err := saveDarwinWorkingIdentityScript.Run(ctx, client, []string{key},
			at.UTC().Format(darwinTimestampLayout), raw, ttl, darwinIdentityHeader).Int()
		if err != nil || got != want {
			t.Fatalf("script binary=%t timestamp=%s should_project=%d want=%d err=%v", binary, at, got, want, err)
		}
	}
	read := func(binary bool, version time.Time, wantTTL int, ref string) {
		t.Helper()
		raw, err := client.Get(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		got := decodeDarwinWorkingIdentity(raw, identity.RID)
		if got.run.Ref != ref || !got.version.Equal(version) || strings.HasPrefix(raw[len(darwinTimestampLayout):], darwinIdentityHeader) != binary {
			t.Fatalf("wrong stored identity/version/format: %+v, %q", got, raw)
		}
		if ttl := client.PTTL(ctx, key).Val(); ttl > time.Duration(wantTTL)*time.Second || ttl < time.Duration(wantTTL-2)*time.Second {
			t.Fatalf("wrong TTL policy: %s, want %ds", ttl, wantTTL)
		}
	}

	save(identity, false, now, 180, 1)
	save(identity, true, now.Add(time.Second), 160, 0) // same tuple: no projection at cutover
	read(true, now.Add(time.Second), 160, "first")
	save(identity, true, now.Add(2*time.Second), 150, 0)  // binary byte-equality fast path
	save(identity, false, now.Add(3*time.Second), 140, 0) // symmetric rollback preserves equality
	read(false, now.Add(3*time.Second), 140, "first")
	identity.Ref = "revised"
	save(identity, true, now.Add(2*time.Second), 120, 0) // stale payload can't alter value/TTL
	read(false, now.Add(3*time.Second), 140, "first")
	save(identity, true, now.Add(4*time.Second), 110, 1)
	read(true, now.Add(4*time.Second), 110, "revised")
	identity.Ref = "refined"
	save(identity, false, now.Add(5*time.Second), 90, 1)
	read(false, now.Add(5*time.Second), 90, "refined")
}

func TestDarwinIdentityWriterStoresMessagePack(t *testing.T) {
	client := setupWireRedis(t)
	previous := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = previous })
	now := time.Now().UTC()
	const rid = "configuration-rid"
	if err := saveDarwinWorkingIdentity(context.Background(), rid, "P00001", "2026-12-16", "journey", now, now); err != nil {
		t.Fatal(err)
	}
	raw, err := client.Get(t.Context(), darwinRIDIdentityKey(rid)).Result()
	if err != nil || len(raw) <= len(darwinTimestampLayout) ||
		!strings.HasPrefix(raw[len(darwinTimestampLayout):], darwinIdentityHeader) {
		t.Fatalf("production writer did not store MessagePack: %q %v", raw, err)
	}
	if got := decodeDarwinWorkingIdentity(raw, rid); got.run.Ref != "journey" || !got.version.Equal(now) {
		t.Fatalf("production write was not readable: %+v", got)
	}
}

func identityFixture(v darwinWorkingIdentity, binary bool) ([]byte, error) {
	if !binary {
		return json.Marshal(v)
	}
	return encodeDarwinIdentityPayload(v)
}

func TestLargeDarwinIdentityRemainsBinary(t *testing.T) {
	id := darwinWorkingIdentity{WorkingRun: realtimestore.WorkingRun{Ref: strings.Repeat("x", 16<<10)}, RID: "foo", UID: "invalid\xff"}
	b, e := encodeDarwinIdentityPayload(id)
	if e != nil || !strings.HasPrefix(string(b), darwinIdentityHeader) {
		t.Fatalf("encode: %v", e)
	}
	x, e := decodeDarwinIdentityPayload(string(b))
	if e != nil || x.Ref != id.Ref || x.UID != "invalid�" {
		t.Fatalf("decode: %v", e)
	}
}
