//go:build !windows

package win32

import (
	"errors"
	"testing"
)

func TestStubsReturnUnsupported(t *testing.T) {
	fns := map[string]func(string) (string, error){
		"ListWindows": ListWindows, "ListControls": ListControls,
		"GetWindowInfo": GetWindowInfo, "ActivateWindow": ActivateWindow,
		"Click": Click, "SendKey": SendKey, "TypeText": TypeText,
		"Screenshot": Screenshot, "Ocr": Ocr, "FindText": FindText,
	}
	for name, fn := range fns {
		_, err := fn(`{}`)
		if !errors.Is(err, ErrUnsupportedPlatform) {
			t.Errorf("%s: want ErrUnsupportedPlatform, got %v", name, err)
		}
	}
}

func TestFindTextInOcr(t *testing.T) {
	ocr := `{"backend":"windows","language":"zh-Hans-CN","text":"Hello World","words":[{"text":"Hello","x":10,"y":20,"w":30,"h":12},{"text":"World","x":45,"y":20,"w":30,"h":12}]}`
	got, err := FindTextInOcr("hello world", ocr)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"backend":"windows","matches":[{"text":"Hello World","x":10,"y":20,"w":65,"h":12}]}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	got, err = FindTextInOcr("not-present", ocr)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"backend":"windows","matches":[]}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
