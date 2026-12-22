package s3

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/itsHenry35/gofakes3"
)

func TestPager_SortsByKeyAndPagesCombined(t *testing.T) {
	list := gofakes3.NewObjectList()
	list.Add(&gofakes3.Content{Key: "d.txt", LastModified: gofakes3.NewContentTime(time.Unix(1, 0))})
	list.Add(&gofakes3.Content{Key: "b.txt", LastModified: gofakes3.NewContentTime(time.Unix(100, 0))})
	list.AddPrefix("c/")
	list.AddPrefix("a/")

	b := newBackend().(*s3Backend)
	page1, err := b.pager(list, gofakes3.ListBucketPage{MaxKeys: 2})
	if err != nil {
		t.Fatalf("pager page1: %v", err)
	}
	if !page1.IsTruncated || page1.NextMarker != "b.txt" {
		t.Fatalf("page1 truncation = %v marker %q, want true %q", page1.IsTruncated, page1.NextMarker, "b.txt")
	}
	if len(page1.CommonPrefixes) != 1 || page1.CommonPrefixes[0].Prefix != "a/" {
		t.Fatalf("page1 prefixes = %+v, want [a/]", page1.CommonPrefixes)
	}
	if len(page1.Contents) != 1 || page1.Contents[0].Key != "b.txt" {
		t.Fatalf("page1 contents = %+v, want [b.txt]", page1.Contents)
	}

	page2, err := b.pager(list, gofakes3.ListBucketPage{MaxKeys: 2, HasMarker: true, Marker: "b.txt"})
	if err != nil {
		t.Fatalf("pager page2: %v", err)
	}
	if page2.IsTruncated || page2.NextMarker != "" {
		t.Fatalf("page2 truncation = %v marker %q, want false empty", page2.IsTruncated, page2.NextMarker)
	}
	if len(page2.CommonPrefixes) != 1 || page2.CommonPrefixes[0].Prefix != "c/" {
		t.Fatalf("page2 prefixes = %+v, want [c/]", page2.CommonPrefixes)
	}
	if len(page2.Contents) != 1 || page2.Contents[0].Key != "d.txt" {
		t.Fatalf("page2 contents = %+v, want [d.txt]", page2.Contents)
	}
}

func TestBuildBucketObjectListPrefixFiltering(t *testing.T) {
	entries := []model.Obj{
		&model.Object{Name: "try_1790746000_1.bin", Size: 1},
		&model.Object{Name: "try_1790746007_32.bin", Size: 2},
		&model.Object{Name: "other.bin", Size: 3},
	}

	noMatch := buildBucketObjectList(
		&gofakes3.Prefix{HasPrefix: true, Prefix: "_selftest/adb"},
		"_selftest",
		entries,
	)
	if len(noMatch.Contents) != 0 || len(noMatch.CommonPrefixes) != 0 {
		t.Fatalf("missing prefix leaked entries: contents=%+v prefixes=%+v", noMatch.Contents, noMatch.CommonPrefixes)
	}

	partial := buildBucketObjectList(
		&gofakes3.Prefix{HasPrefix: true, Prefix: "_selftest/try_17907"},
		"_selftest",
		entries,
	)
	if len(partial.CommonPrefixes) != 0 {
		t.Fatalf("unexpected prefixes: %+v", partial.CommonPrefixes)
	}
	if len(partial.Contents) != 2 {
		t.Fatalf("expected 2 matching contents, got %d: %+v", len(partial.Contents), partial.Contents)
	}
	for _, obj := range partial.Contents {
		if !strings.HasPrefix(obj.Key, "_selftest/try_17907") {
			t.Fatalf("non-matching key leaked: %q", obj.Key)
		}
	}
}

func TestBuildBucketObjectListDelimiterRollup(t *testing.T) {
	entries := []model.Obj{
		&model.Object{Name: "adb", IsFolder: true},
		&model.Object{Name: "root.txt", Size: 4},
	}
	got := buildBucketObjectList(
		&gofakes3.Prefix{HasPrefix: true, Prefix: "_selftest/", HasDelimiter: true, Delimiter: "/"},
		"_selftest",
		entries,
	)
	if len(got.CommonPrefixes) != 1 || got.CommonPrefixes[0].Prefix != "_selftest/adb/" {
		t.Fatalf("common prefixes = %+v, want [_selftest/adb/]", got.CommonPrefixes)
	}
	if len(got.Contents) != 1 || got.Contents[0].Key != "_selftest/root.txt" {
		t.Fatalf("contents = %+v, want [_selftest/root.txt]", got.Contents)
	}
}

func TestListBucket_FastPathWinsAndFiltersPrefix(t *testing.T) {
	oldBuckets, _ := op.Cache.GetSetting(conf.S3Buckets)
	op.Cache.SetSetting(conf.S3Buckets, &model.SettingItem{
		Key:   conf.S3Buckets,
		Value: `[{"name":"list-race-bucket","paths":["/fake/slow","/fake/fast"],"policy":"any"}]`,
	})
	oldListPath := listPathFn
	block := make(chan struct{})
	closed := false
	closeBlock := func() {
		if !closed {
			closed = true
			close(block)
		}
	}
	t.Cleanup(func() {
		listPathFn = oldListPath
		if oldBuckets != nil {
			op.Cache.SetSetting(conf.S3Buckets, oldBuckets)
		} else {
			op.Cache.SetSetting(conf.S3Buckets, &model.SettingItem{Key: conf.S3Buckets, Value: ""})
		}
		closeBlock()
	})

	listPathFn = func(ctx context.Context, fullPath string) ([]model.Obj, error) {
		if strings.HasPrefix(fullPath, "/fake/slow") {
			select {
			case <-block:
				return nil, context.Canceled
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []model.Obj{
			&model.Object{Name: "try_1790746000_1.bin", Size: 10},
			&model.Object{Name: "other.bin", Size: 20},
		}, nil
	}

	b := newBackend().(*s3Backend)
	ctx := context.Background()
	start := time.Now()
	got, err := b.ListBucket(ctx, "list-race-bucket",
		&gofakes3.Prefix{HasPrefix: true, Prefix: "_selftest/try_17907"},
		gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("ListBucket: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("ListBucket blocked on slow path for %v", elapsed)
	}
	if len(got.Contents) != 1 || got.Contents[0].Key != "_selftest/try_1790746000_1.bin" {
		t.Fatalf("ListBucket contents = %+v", got.Contents)
	}

	// A missing partial prefix must also come back immediately with no siblings.
	start = time.Now()
	empty, err := b.ListBucket(ctx, "list-race-bucket",
		&gofakes3.Prefix{HasPrefix: true, Prefix: "_selftest/adb"},
		gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("ListBucket missing prefix: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("ListBucket missing prefix blocked for %v", elapsed)
	}
	if len(empty.Contents) != 0 || len(empty.CommonPrefixes) != 0 {
		t.Fatalf("missing prefix returned entries: contents=%+v prefixes=%+v", empty.Contents, empty.CommonPrefixes)
	}
}
