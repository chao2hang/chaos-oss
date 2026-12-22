// Credits: https://pkg.go.dev/github.com/rclone/rclone@v1.65.2/cmd/serve/s3
// Package s3 implements a fake s3 server for openlist
package s3

import (
	"sort"

	"github.com/itsHenry35/gofakes3"
)

type pagerItem struct {
	key     string
	prefix  string
	content *gofakes3.Content
}

// pager splits the object list into multiple pages. S3 lists keys in
// lexicographic order across both Contents and CommonPrefixes, treats the
// marker as exclusive, and sets IsTruncated only when more matching items
// remain after the returned page.
func (db *s3Backend) pager(list *gofakes3.ObjectList, page gofakes3.ListBucketPage) (*gofakes3.ObjectList, error) {
	items := make([]pagerItem, 0, len(list.Contents)+len(list.CommonPrefixes))
	for _, obj := range list.Contents {
		items = append(items, pagerItem{key: obj.Key, content: obj})
	}
	for _, obj := range list.CommonPrefixes {
		items = append(items, pagerItem{key: obj.Prefix, prefix: obj.Prefix})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].key == items[j].key {
			return items[i].content != nil && items[j].content == nil
		}
		return items[i].key < items[j].key
	})

	if page.Marker != "" {
		idx := sort.Search(len(items), func(i int) bool {
			return items[i].key > page.Marker
		})
		items = items[idx:]
	}

	maxKeys := int(page.MaxKeys)
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	truncated := len(items) > maxKeys
	if truncated {
		items = items[:maxKeys]
	}

	response := gofakes3.NewObjectList()
	for _, item := range items {
		if item.content != nil {
			response.Add(item.content)
		} else {
			response.AddPrefix(item.prefix)
		}
	}
	if truncated && len(items) > 0 {
		response.IsTruncated = true
		response.NextMarker = items[len(items)-1].key
	}
	return response, nil
}
