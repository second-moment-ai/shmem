package cli

import (
	"fmt"
	"net"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/docs"
)

func newDocsCmd() *cobra.Command {
	var port int
	cmd := &cobra.Command{
		Use:   "docs",
		Short: "Open the shmem documentation in your browser",
		RunE: func(cmd *cobra.Command, args []string) error {
			return serveDocs(port)
		},
	}
	cmd.Flags().IntVarP(&port, "port", "p", 0, "Port (default: random available)")
	return cmd
}

func serveDocs(port int) error {
	docFS, err := docs.FS()
	if err != nil {
		return fmt.Errorf("load docs: %w", err)
	}

	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	url := fmt.Sprintf("http://%s", listener.Addr().String())
	fmt.Printf("Serving shmem docs at %s\n", url)
	fmt.Println("Press Ctrl+C to stop.")

	reportBrowserOpen(url)

	return http.Serve(listener, http.FileServer(http.FS(docFS)))
}
