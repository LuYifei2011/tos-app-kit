package files_test

import (
	"archive/zip"
	"net/http"

	nasfiles "github.com/LuYifei2011/tos-app-kit/go/files"
)

func ExampleHandler_Register() {
	mux := http.NewServeMux()
	handler, err := nasfiles.NewHandler(nasfiles.Options{AppID: "my-app"})
	if err != nil {
		panic(err)
	}
	defer handler.Close()
	handler.Register(mux)
	// Pass mux to the application's existing HTTP server.
	// In the browser: createTosApp({ id: 'my-app', files: true }).
}

// Read the ZIP directory without staging the archive on the NAS.
func ExampleHandler_Open() {
	listZIP := func(h *nasfiles.Handler, r *http.Request, name string) ([]string, error) {
		f, err := h.Open(r, name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		z, err := zip.NewReader(f, f.Size())
		if err != nil {
			return nil, err
		}
		names := make([]string, len(z.File))
		for i, member := range z.File {
			names[i] = member.Name
		}
		if err := f.Verify(); err != nil {
			return nil, err
		}
		return names, nil
	}
	_ = listZIP
}
