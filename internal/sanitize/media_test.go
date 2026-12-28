package sanitize

import "testing"

func TestRewriteMedia(t *testing.T) {
	fn := func(raw string) string {
		if raw == "https://bad.example/x" {
			return ""
		}
		return "/media/" + raw[len("https://"):]
	}
	in := `<p>a</p><audio controls src="https://a.example/1.mp3"></audio>` +
		`<video poster="/img/p"><source src="https://v.example/2.mp4" type="video/mp4"><source src="https://bad.example/x"></video>` +
		`<picture><source srcset="https://i.example/3.jpg"></picture><source src="https://outside.example/4">`
	want := `<p>a</p><audio controls="" src="/media/a.example/1.mp3"></audio>` +
		`<video poster="/img/p"><source src="/media/v.example/2.mp4" type="video/mp4"><source></video>` +
		`<picture><source srcset="https://i.example/3.jpg"></picture><source src="https://outside.example/4">`
	if got := RewriteMedia(in, fn); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
