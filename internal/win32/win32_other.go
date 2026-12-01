//go:build !windows

package win32

// 非 Windows 构建：保留全部符号，让宿主函数在 JS 侧始终存在，
// 但调用时给出明确错误，而不是 undefined 异常。

func ListWindows(string) (string, error)    { return "", ErrUnsupportedPlatform }
func ListControls(string) (string, error)   { return "", ErrUnsupportedPlatform }
func GetWindowInfo(string) (string, error)  { return "", ErrUnsupportedPlatform }
func ActivateWindow(string) (string, error) { return "", ErrUnsupportedPlatform }
func Click(string) (string, error)          { return "", ErrUnsupportedPlatform }
func SendKey(string) (string, error)        { return "", ErrUnsupportedPlatform }
func TypeText(string) (string, error)       { return "", ErrUnsupportedPlatform }
func Screenshot(string) (string, error)     { return "", ErrUnsupportedPlatform }
func Ocr(string) (string, error)            { return "", ErrUnsupportedPlatform }
func FindText(string) (string, error)       { return "", ErrUnsupportedPlatform }
