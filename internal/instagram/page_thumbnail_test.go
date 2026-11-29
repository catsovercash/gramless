package instagram

import (
	"encoding/json"
	"testing"
)

func TestProfileGridThumbnail(t *testing.T) {
	const full = "https://a.cdninstagram.com/full.jpg"
	const compact = "https://a.cdninstagram.com/compact.jpg"
	const tiny = "https://a.cdninstagram.com/tiny.jpg"
	const display = "https://a.cdninstagram.com/display.jpg"
	const video = "https://a.fbcdn.net/video.mp4"
	const candidates = `"image_versions2":{"candidates":[{"url":"` + full + `","width":1080},{"url":"https://example.test/bad.jpg","width":480},{"url":"` + compact + `","width":360},{"url":"` + tiny + `","width":150}]}`
	const profile = `{"polaris_ordered_timeline_connection":{"edges":[
		{"node":{"code":"AbCdEf12345",` + candidates + `}},
		{"node":{"code":"AbCdEf12346","carousel_media":[{` + candidates + `}]}},
		{"node":{"code":"AbCdEf12347","media_type":2,` + candidates + `,"video_versions":[{"url":"` + video + `"}]}},
		{"node":{"code":"AbCdEf12348","display_uri":"` + display + `"}},
		{"node":{"code":"AbCdEf12349","image_versions2":{"candidates":[{"url":"` + full + `"}]}}},
		{"node":{"code":"AbCdEf12340","image_versions2":{"candidates":[{"url":"` + full + `","width":1080},{"url":"` + display + `","width":640}]}}}
	]}}`

	var data profileData
	if err := json.Unmarshal([]byte(profile), &data); err != nil {
		t.Fatal(err)
	}
	posts := data.profile().Posts
	want := []string{compact, compact, compact, display, full, display}
	if len(posts) != len(want) {
		t.Fatalf("got %d previews, want %d", len(posts), len(want))
	}
	for i, preview := range posts {
		if preview.ThumbnailURL != want[i] {
			t.Errorf("preview %d has thumbnail %q, want %q", i, preview.ThumbnailURL, want[i])
		}
	}

	image := data.Timeline.Edges[0].Node
	post, ok := image.post(image.Code)
	if !ok || len(post.Media) != 1 || post.Media[0].URL != full {
		t.Errorf("post image has media %+v, want full-size image %q", post.Media, full)
	}
	clip := data.Timeline.Edges[2].Node
	post, ok = clip.post(clip.Code)
	if !ok || len(post.Media) != 1 || post.Media[0].URL != video || post.Media[0].PosterURL != full {
		t.Errorf("video post has media %+v, want video %q with full-size poster %q", post.Media, video, full)
	}
}
