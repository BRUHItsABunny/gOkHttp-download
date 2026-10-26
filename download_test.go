package gokhttp_download

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	crypto_utils "github.com/BRUHItsABunny/crypto-utils"
	gokhttp_client "github.com/BRUHItsABunny/gOkHttp/client"
	"github.com/BRUHItsABunny/gOkHttp/requests"
	"github.com/joho/godotenv"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

func hashSHA(fileLocation, expectedHash string) (string, error) {
	f, err := os.Open(fileLocation)
	if err != nil {
		return "", fmt.Errorf(": %w", err)
	}
	fileBytes, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf(": %w", err)
	}

	hashBytes := crypto_utils.SHA256hash(fileBytes)
	hash := hex.EncodeToString(hashBytes)
	if hash != expectedHash {
		return hash, errors.New("hash not match")
	}
	return hash, nil
}

func initTestEnv() {
	err := godotenv.Load(".env")
	if err != nil {
		panic(fmt.Errorf("godotenv.Load: %w", err))
	}
}

func initHClient() (*http.Client, error) {
	clientOpts := []gokhttp_client.Option{}
	if os.Getenv("USE_PROXY") == "true" {
		clientOpts = append(clientOpts, gokhttp_client.NewProxyOption(os.Getenv("OPT_PROXY")))
	}
	return gokhttp_client.NewHTTPClient(clientOpts...)
}

func TestThreadedDownloadTask_Download(t *testing.T) {
	initTestEnv()
	hClient, err := initHClient()
	if err != nil {
		t.Error(err)
	}

	headers := http.Header{
		"User-Agent": {"bunny"},
	}
	values := url.Values{
		"param1": {"bunny"},
	}
	reqOpts := []gokhttp_requests.Option{
		gokhttp_requests.NewHeaderOption(headers),
		gokhttp_requests.NewURLParamOption(values),
	}

	global := NewGlobalDownloadTracker(time.Second * time.Duration(3))
	global.PollIP(hClient)
	task, err := NewThreadedDownloadTask(context.Background(), hClient, global, os.Getenv("THREADED_TEST_NAME"), os.Getenv("THREADED_TEST"), 3, 0, reqOpts...)
	if err != nil {
		t.Error(err)
	}

	go func() {
		err := task.Download(context.Background())
		if err != nil {
			t.Error(err)
		}
	}()
	global.TotalFiles.Inc()
	for {
		if global.GraceFulStop.Load() || global.IdleTimeoutExceeded() {
			global.Stop()
			break
		}
		fmt.Println(global.Tick(true))
		time.Sleep(time.Second)
	}

	hash, err := hashSHA(os.Getenv("THREADED_TEST_NAME"), os.Getenv("THREADED_SHA_256"))
	if err != nil {
		t.Error(err)
	}
	fmt.Println(fmt.Sprintf("hash: %s", hash))

}

func TestStreamHLSTask_Download(t *testing.T) {
	initTestEnv()
	hClient, err := initHClient()
	if err != nil {
		t.Error(err)
	}

	global := NewGlobalDownloadTracker(time.Second * time.Duration(10))
	global.PollIP(hClient)
	task, err := NewStreamHLSTask(global, hClient, os.Getenv("HLS_TEST"), fmt.Sprintf("%s_%d.ts", os.Getenv("HLS_TEST_NAME"), time.Now().Unix()), os.Getenv("HLS_SAVE_SEGMENTS") == "true")
	if err != nil {
		t.Error(err)
	}

	go func() {
		err := task.Download(context.Background())
		if err != nil {
			t.Error(err)
		}
	}()

	go func() {
		ticker := time.Tick(time.Second)
		timeout := time.Tick(time.Duration(2) * time.Minute)
		for {
			select {
			case <-ticker:
				break
			case <-timeout:
				global.GraceFulStop.Store(true)
				break
			}

			if global.GraceFulStop.Load() {
				break
			}
		}
	}()

	global.TotalFiles.Inc()
	for {
		if global.GraceFulStop.Load() || global.IdleTimeoutExceeded() {
			global.Stop()
			break
		}
		fmt.Println(global.Tick(true))
		time.Sleep(time.Second)
	}
}

// TestStreamHLSTask_Download_Encrypted downloads an AES-128 (or SAMPLE-AES)
// encrypted HLS stream and verifies the decrypted output.
//
// Configure via .env:
//
//	HLS_ENC_TEST        - URL of the encrypted HLS manifest (master or media)
//	HLS_ENC_TEST_NAME   - output file base path (".ts" is appended)
//	HLS_ENC_SHA_256     - (optional) expected SHA-256 of the muxed output
//	HLS_ENC_IDLE        - (optional) idle timeout, e.g. "30s" (default 1m)
//
// The run ends when the tracker detects no traffic for the idle timeout
// (built into GlobalDownloadTracker). For VOD this fires shortly after the last
// segment; for a live stream it fires once the stream stops producing data.
// The test is skipped when HLS_ENC_TEST is unset.
func TestStreamHLSTask_Download_Encrypted(t *testing.T) {
	initTestEnv()

	manifestURL := os.Getenv("HLS_ENC_TEST")
	if manifestURL == "" {
		t.Skip("HLS_ENC_TEST not set; skipping encrypted HLS download test")
	}

	hClient, err := initHClient()
	if err != nil {
		t.Fatal(err)
	}

	idleTimeout := time.Minute
	if v := os.Getenv("HLS_ENC_IDLE"); v != "" {
		if parsed, perr := time.ParseDuration(v); perr == nil {
			idleTimeout = parsed
		}
	}

	global := NewGlobalDownloadTracker(idleTimeout)
	global.PollIP(hClient)

	outName := fmt.Sprintf("%s_%d.ts", os.Getenv("HLS_ENC_TEST_NAME"), time.Now().Unix())
	task, err := NewStreamHLSTask(global, hClient, manifestURL, outName, os.Getenv("HLS_SAVE_SEGMENTS") == "true")
	if err != nil {
		t.Fatal(err)
	}

	downloadErr := make(chan error, 1)
	go func() {
		downloadErr <- task.Download(context.Background())
	}()

	global.TotalFiles.Inc()
	for {
		if global.GraceFulStop.Load() || global.IdleTimeoutExceeded() {
			global.Stop()
			break
		}
		fmt.Println(global.Tick(true))
		time.Sleep(time.Second)
	}

	if err := <-downloadErr; err != nil {
		t.Fatalf("task.Download: %v", err)
	}

	finalName := task.FileLocation.Load()
	info, err := os.Stat(finalName)
	if err != nil {
		t.Fatalf("output not created: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("output file is empty — decryption likely produced no usable data")
	}
	fmt.Printf("decrypted output: %s (%d bytes)\n", finalName, info.Size())

	if expected := os.Getenv("HLS_ENC_SHA_256"); expected != "" {
		hash, err := hashSHA(finalName, expected)
		if err != nil {
			t.Errorf("hash mismatch: got %s, %v", hash, err)
		}
		fmt.Printf("hash: %s\n", hash)
	}
}

func TestGetCurrentIPAddress(t *testing.T) {
	initTestEnv()
	hClient, err := initHClient()
	if err != nil {
		t.Error(err)
	}
	fmt.Println(GetCurrentIPAddress(hClient))
}

func TestStreamMuxer(t *testing.T) {
	// TODO: Collect segments and a glitching final muxed result.
}
