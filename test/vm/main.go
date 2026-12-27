// Command vm は、Debian 13 の VM を起動し、その中で root として Go のテストを動かす。
// 使い方は README.md にある。
package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

//go:embed guest.sh
var guestScript []byte

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "vm: "+format+"\n", args...)
}

func main() {
	run := flag.String("run", "", "この正規表現に合うテストだけを動かす（go test の -run と同じ）")
	timeout := flag.Duration("timeout", 5*time.Minute, "VM の起動からテストの終了までの制限時間")
	logDir := flag.String("logs", "", "ログを置く新しいディレクトリ（既定は一時ディレクトリで、成功したら消す）")
	flag.Parse()
	packages := flag.Args()
	if len(packages) == 0 {
		packages = []string{"./test/vm/tests/..."}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := start(cancelWithParent(ctx), packages, *run, *logDir, *timeout); err != nil {
		logf("失敗: %v", err)
		os.Exit(1)
	}
	logf("成功")
}

// cancelWithParent は、親プロセスが終わったら取り消される ctx を返す。
// go run は SIGTERM を伝えずに終わるため、これがないと VM が残る。
func cancelWithParent(ctx context.Context) context.Context {
	ctx, cancel := context.WithCancelCause(ctx)
	parent := os.Getppid()
	go func() {
		for os.Getppid() == parent {
			time.Sleep(time.Second)
		}
		cancel(errors.New("親プロセスが終了した"))
	}()
	return ctx
}

func start(ctx context.Context, packages []string, run, logDir string, timeout time.Duration) error {
	im, ok := images[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("対応していない CPU: %s", runtime.GOARCH)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	imagePath, err := im.fetch(ctx, filepath.Join(cache, "internet-service-vm"))
	if err != nil {
		return fmt.Errorf("イメージの取得: %w", err)
	}

	seed, err := os.MkdirTemp("", "vm-seed-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(seed)
	if err := writeSeed(ctx, seed, packages, run); err != nil {
		return err
	}

	keepLogs := logDir != ""
	if keepLogs {
		err = os.MkdirAll(filepath.Dir(logDir), 0o755)
		if err == nil {
			// 前回の result を読まないよう、すでにあるディレクトリは使わない。
			err = os.Mkdir(logDir, 0o755)
		}
	} else {
		logDir, err = os.MkdirTemp("", "vm-logs-")
	}
	if err != nil {
		return err
	}

	command, err := qemuCommand(runtime.GOOS, runtime.GOARCH, imagePath, seed, logDir)
	if err != nil {
		return err
	}
	began := time.Now()
	logf("VM を起動する")
	if err := runVM(ctx, command, logDir, timeout); err != nil {
		if out, readErr := os.ReadFile(filepath.Join(logDir, "console.log")); readErr == nil {
			// 端末を操作する制御文字を除く。
			lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(string(out)), "\x1b", ""), "\n")
			logf("コンソールの最後の部分:\n%s", strings.Join(lines[max(0, len(lines)-40):], "\n"))
		}
		logf("ログ: %s", logDir)
		return err
	}
	logf("VM の実行時間: %s", time.Since(began).Round(time.Second))
	if !keepLogs {
		return os.RemoveAll(logDir)
	}
	return nil
}

// writeSeed は、VM に渡すファイル（cloud-init の設定とテストの実行ファイル）を dir に作る。
func writeSeed(ctx context.Context, dir string, packages []string, run string) error {
	args := "-test.v\n"
	if run != "" {
		args += "-test.run=" + run + "\n"
	}
	for name, content := range map[string][]byte{
		"meta-data": []byte("instance-id: vmtest\nlocal-hostname: vmtest\n"),
		"user-data": guestScript,
		"args":      []byte(args),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			return err
		}
	}

	build := exec.CommandContext(ctx, "go", append([]string{"test", "-c", "-o", dir + "/"}, packages...)...)
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("テストのビルド: %w", err)
	}
	tests, err := filepath.Glob(filepath.Join(dir, "*.test"))
	if err != nil {
		return err
	}
	if len(tests) == 0 {
		return fmt.Errorf("テストがない: %s", strings.Join(packages, " "))
	}
	return nil
}

func qemuCommand(goos, goarch, imagePath, seed, logDir string) ([]string, error) {
	var command []string
	switch goarch {
	case "amd64":
		// 画面は使わないが、VGA がないと GRUB の直後にカーネルが落ちる。
		command = []string{"qemu-system-x86_64", "-machine", "q35", "-device", "VGA"}
	case "arm64":
		command = []string{"qemu-system-aarch64", "-machine", "virt", "-bios", "edk2-aarch64-code.fd"}
	default:
		return nil, fmt.Errorf("対応していない CPU: %s", goarch)
	}
	// 遅いエミュレーションには切り替えず、使えなければ失敗させる。
	switch goos {
	case "linux":
		command = append(command, "-accel", "kvm")
	case "darwin":
		command = append(command, "-accel", "hvf")
	default:
		return nil, fmt.Errorf("対応していない OS: %s", goos)
	}
	return append(command,
		"-cpu", "host", "-smp", "2", "-m", "2048",
		"-nodefaults", "-display", "none", "-no-reboot",
		"-serial", "file:"+filepath.Join(logDir, "console.log"),
		// 書き込みは QEMU の一時ファイルに入り、終了すると消える。
		"-drive", "if=none,id=disk,format=qcow2,snapshot=on,file="+imagePath,
		// 指定しないと、amd64 の BIOS は設定用のディスクから起動しようとして止まる。
		"-device", "virtio-blk-pci,drive=disk,bootindex=0",
		// cloud-init は CIDATA という名前のディスクから設定を読む。
		"-blockdev", "driver=vvfat,node-name=seed,read-only=on,label=CIDATA,dir="+seed,
		"-device", "virtio-blk-pci,drive=seed",
		"-nic", "user,model=virtio-net-pci,ipv6=off",
		"-device", "virtio-rng-pci",
		"-device", "virtio-serial-pci",
		// stdio は標準入力が閉じると切断扱いになり、VM の書き込みが止まるので使わない。
		"-chardev", "file,id=log,path=/dev/stdout",
		"-device", "virtserialport,chardev=log,name=log",
		"-chardev", "file,id=result,path="+filepath.Join(logDir, "result"),
		"-device", "virtserialport,chardev=result,name=result",
	), nil
}

// runVM は、VM が終わるまで待つ。VM の中のスクリプトが result に 0 を
// 書いたときだけ成功とし、途中で止まった場合や書かれなかった場合は失敗とする。
func runVM(ctx context.Context, command []string, logDir string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("%s 以内に終わらなかった", timeout))
	defer cancel()

	output, err := os.Create(filepath.Join(logDir, "test.log"))
	if err != nil {
		return err
	}
	defer output.Close()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdout = io.MultiWriter(os.Stdout, output)
	cmd.Stderr = io.MultiWriter(os.Stderr, output)
	cmd.WaitDelay = 5 * time.Second
	err = cmd.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("VM を止めた: %w", context.Cause(ctx))
	}
	if err != nil {
		return fmt.Errorf("QEMU: %w", err)
	}
	result, err := os.ReadFile(filepath.Join(logDir, "result"))
	if err != nil {
		return fmt.Errorf("結果を受け取れなかった: %w", err)
	}
	switch status := strings.TrimSpace(string(result)); status {
	case "0":
		// -run の書き間違いなどで、何も確かめずに成功するのを防ぐ。
		tested, err := os.ReadFile(output.Name())
		if err == nil && !bytes.Contains(tested, []byte("--- PASS: ")) {
			err = errors.New("動いたテストがない")
		}
		return err
	case "":
		return errors.New("結果を書かずに VM が終了した")
	default:
		return fmt.Errorf("VM の中のテストが失敗した（終了コード %s）", status)
	}
}
