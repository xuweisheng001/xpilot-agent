package llm

import (
	"context"
	"errors"
	"testing"
)

func TestFallbackUsesSecondWhenFirstFails(t *testing.T) {
	bad := &stubCompleter{err: errors.New("primary down")}
	good := &stubCompleter{}
	f := NewFallback(bad, good)

	resp, err := f.Complete(context.Background(), Request{})
	if err != nil {
		t.Fatalf("降级后应成功: %v", err)
	}
	if resp.Content != "ok" {
		t.Fatalf("应来自第二个 completer，实际 %q", resp.Content)
	}
	if bad.calls != 1 || good.calls != 1 {
		t.Fatalf("调用次数不对: bad=%d good=%d", bad.calls, good.calls)
	}
}

func TestFallbackAllFail(t *testing.T) {
	a := &stubCompleter{err: errors.New("a")}
	b := &stubCompleter{err: errors.New("b")}
	if _, err := NewFallback(a, b).Complete(context.Background(), Request{}); err == nil {
		t.Fatal("全部失败应返回错误")
	}
}

func TestFallbackSingle(t *testing.T) {
	a := &stubCompleter{}
	if NewFallback(a) != a {
		t.Fatal("只有一个时应原样返回")
	}
	if NewFallback(nil, nil) != nil {
		t.Fatal("全 nil 应返回 nil")
	}
}

func TestWithModelClonesClient(t *testing.T) {
	c := &Client{Model: "big"}
	c2 := c.WithModel("small")
	if c.Model != "big" || c2.Model != "small" {
		t.Fatalf("WithModel 应返回副本，不修改原 client: %q %q", c.Model, c2.Model)
	}
}
