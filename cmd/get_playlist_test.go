package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPlaylistWaitsForEndList(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprint(closed), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:10,\nsegment.ts\n")
				if closed {
					fmt.Fprint(w, "#EXT-X-ENDLIST\n")
				}
			}))
			defer server.Close()
			urls, err := fetchPlaylistSegments(context.Background(), server.URL+"/live.m3u8")
			if !closed {
				if !errors.Is(err, errLiveNotReady) {
					t.Fatalf("open playlist accepted: %v", err)
				}
			} else if err != nil || len(urls.sliceURLs) != 1 || urls.segments[0].Duration != 10 || urls.sliceURLs[0] != server.URL+"/segment.ts" {
				t.Fatalf("closed playlist: %v %v", urls, err)
			}
		})
	}
}
