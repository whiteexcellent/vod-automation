package composition

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const maxFontBytes = 8 << 20

// systemFont chooses a fixed local font. The document cannot select a font
// family or path, and no font is fetched. Using a generated relative fontfile
// avoids fontconfig-dependent family lookup and Windows filter escaping.
func systemFont() (string, error) {
	var candidates []string
	if runtime.GOOS == "windows" {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = "C:\\Windows"
		}
		candidates = []string{filepath.Join(root, "Fonts", "arial.ttf"), filepath.Join(root, "Fonts", "segoeui.ttf")}
	} else if runtime.GOOS == "darwin" {
		candidates = []string{"/System/Library/Fonts/Supplemental/Arial.ttf", "/System/Library/Fonts/Supplemental/Helvetica.ttf"}
	} else {
		candidates = []string{"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf", "/usr/share/fonts/truetype/liberation2/LiberationSans-Regular.ttf", "/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf", "/usr/share/fonts/TTF/DejaVuSans.ttf"}
	}
	for _, p := range candidates {
		if !filepath.IsAbs(p) || strings.HasPrefix(p, "\\\\") || strings.HasPrefix(p, "//") {
			continue
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 && st.Size() <= maxFontBytes {
			return p, nil
		}
	}
	return "", errors.New("no supported local system font available")
}

func stageFont(work string) error {
	p, err := systemFont()
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() < 1 || st.Size() > maxFontBytes {
		return errors.New("invalid system font")
	}
	dst, err := os.OpenFile(filepath.Join(work, "font.ttf"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, copyErr := io.CopyBuffer(dst, io.LimitReader(f, maxFontBytes+1), make([]byte, 64<<10))
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n != st.Size() || n > maxFontBytes {
		return errors.New("system font changed during copy")
	}
	return nil
}
