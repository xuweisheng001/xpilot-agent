// Command load 是对 API 的轻量压测工具（只为拿容量数据，不是专业压测器）。
//
//	go run ./cmd/load -url http://localhost:8080 -token tok -n 200 -c 20
//
// 输出：QPS、p50/p95/p99 延迟、错误数。用于回答"这套系统单机能扛多少"。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	url := flag.String("url", "http://localhost:8080", "API 地址")
	token := flag.String("token", "", "Bearer token")
	n := flag.Int("n", 100, "总请求数")
	c := flag.Int("c", 10, "并发数")
	path := flag.String("path", "/workorders", "请求路径")
	method := flag.String("method", "POST", "HTTP 方法")
	body := flag.String("body", `{"sn":"SN-M1-0001","description":"laser no output","locale":"en-US"}`, "请求体")
	flag.Parse()

	client := &http.Client{Timeout: 60 * time.Second}

	var (
		ok, fail int64
		mu       sync.Mutex
		lat      = make([]time.Duration, 0, *n)
		wg       sync.WaitGroup
		start    = time.Now()
	)

	jobs := make(chan int, *n)
	for i := 0; i < *n; i++ {
		jobs <- i
	}
	close(jobs)

	for w := 0; w < *c; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				t0 := time.Now()
				req, _ := http.NewRequest(*method, *url+*path, bytes.NewBufferString(*body))
				req.Header.Set("Content-Type", "application/json")
				if *token != "" {
					req.Header.Set("Authorization", "Bearer "+*token)
				}
				resp, err := client.Do(req)
				d := time.Since(t0)

				mu.Lock()
				lat = append(lat, d)
				mu.Unlock()

				if err != nil || resp.StatusCode >= 400 {
					atomic.AddInt64(&fail, 1)
					if resp != nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				atomic.AddInt64(&ok, 1)
			}
		}()
	}
	wg.Wait()

	elapsed := time.Since(start)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })

	fmt.Printf("请求: %d  并发: %d  耗时: %s\n", *n, *c, elapsed.Round(time.Millisecond))
	fmt.Printf("成功: %d  失败: %d  QPS: %.1f\n", ok, fail, float64(*n)/elapsed.Seconds())
	fmt.Printf("延迟: p50=%s p95=%s p99=%s\n", pct(lat, 0.50), pct(lat, 0.95), pct(lat, 0.99))

	if fail > 0 {
		os.Exit(1)
	}
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[int(float64(len(d)-1)*p)]
}
