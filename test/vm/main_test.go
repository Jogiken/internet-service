package main

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFetchVerifiesChecksum(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Write([]byte("image"))
	}))
	defer server.Close()
	sum := sha512.Sum512([]byte("image"))
	good := image{url: server.URL + "/a.qcow2", sha512: hex.EncodeToString(sum[:])}
	cache := t.TempDir()

	fetch := func(wantRequests int) {
		t.Helper()
		path, err := good.fetch(t.Context(), cache)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != "image" {
			t.Fatalf("中身 = %q", got)
		}
		if requests != wantRequests {
			t.Fatalf("ダウンロードの回数 = %d、期待 = %d", requests, wantRequests)
		}
	}
	fetch(1)
	fetch(1) // キャッシュを使う
	if err := os.WriteFile(filepath.Join(cache, "a.qcow2"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	fetch(2) // 壊れたキャッシュは使わない

	bad := image{url: server.URL + "/b.qcow2", sha512: "00"}
	if _, err := bad.fetch(t.Context(), cache); err == nil {
		t.Error("チェックサムの違うイメージを受け入れた")
	}
	if files, _ := os.ReadDir(cache); len(files) != 1 {
		t.Errorf("使わないファイルが残っている: %v", files)
	}
}

// QEMU の代わりに sh を動かし、成功と見なす条件を確かめる。
func TestRunVMResult(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		ok     bool
	}{
		"成功":            {"echo '--- PASS: TestX'; echo 0 >result", true},
		"動いたテストがない":     {"echo 0 >result", false},
		"テストの失敗":        {"echo 1 >result", false},
		"結果が空":          {": >result", false},
		"結果がない":         {"true", false},
		"QEMU の異常終了":    {"echo '--- PASS: TestX'; echo 0 >result; exit 1", false},
		"成功と書いた後に止まらない": {"echo '--- PASS: TestX'; echo 0 >result; exec sleep 60", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			err := runVM(t.Context(), []string{"sh", "-c", `cd "$0" && ` + tc.script, dir}, dir, time.Second)
			if (err == nil) != tc.ok {
				t.Errorf("err = %v、成功の期待 = %v", err, tc.ok)
			}
		})
	}
}

func TestRunVMStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	began := time.Now()
	if err := runVM(ctx, []string{"sleep", "60"}, t.TempDir(), time.Minute); err == nil {
		t.Error("取り消したのに成功した")
	}
	if time.Since(began) > 30*time.Second {
		t.Error("取り消してもすぐに止まらない")
	}
}
