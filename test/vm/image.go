package main

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// image は、版とチェックサムを固定した VM のイメージ。
type image struct {
	url    string
	sha512 string
}

const imageBase = "https://cloud.debian.org/images/cloud/trixie/20261217-2695/"

// images は GOARCH ごとの公式イメージ。版を変えるときは、
// 同じ場所の SHA512SUMS からチェックサムも写す。
var images = map[string]image{
	"amd64": {
		url:    imageBase + "debian-13-genericcloud-amd64-20261217-2695.qcow2",
		sha512: "95353a3ba8480eb3560ccbb6cff82738d9d0fb066cc30fff9ce8d6978468f8cb82d5b935b8f150d3f481f33dba62be6b2236e7a79111e33569762269867a2e42",
	},
	"arm64": {
		url:    imageBase + "debian-13-genericcloud-arm64-20261217-2695.qcow2",
		sha512: "d9edec26f04bb196caa6d49e351be5b2b1e34db01cfb954b4a70da605b4c64e2128b7520c8ca25e226da2c504ca56c35df186c3ee62368aa62b5a615c283135c",
	},
}

// fetch は、チェックサムを確かめたイメージのパスを返す。
// キャッシュにあっても毎回確かめ、合わなければダウンロードし直す。
func (im image) fetch(ctx context.Context, cacheDir string) (string, error) {
	path := filepath.Join(cacheDir, filepath.Base(im.url))
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		sum := sha512.New()
		if _, err := io.Copy(sum, f); err != nil {
			return "", err
		}
		if hex.EncodeToString(sum.Sum(nil)) == im.sha512 {
			return path, nil
		}
		logf("キャッシュのチェックサムが合わないため、ダウンロードし直す: %s", path)
	}

	logf("ダウンロードする: %s", im.url)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, im.url, nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", im.url, res.Status)
	}
	// 途中で止まったファイルを使わないよう、確かめてから名前を付ける。
	tmp, err := os.CreateTemp(cacheDir, "download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	sum := sha512.New()
	if _, err := io.Copy(io.MultiWriter(tmp, sum), res.Body); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != im.sha512 {
		return "", fmt.Errorf("%s: チェックサムが合わない: %s", im.url, got)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}
