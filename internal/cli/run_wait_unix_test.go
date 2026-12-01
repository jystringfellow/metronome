//go:build unix

package cli

func descendantOutputCases() []descendantOutputCase {
	return []descendantOutputCase{
		{name: "exited", args: []string{"sh", "-c", "sleep 20 >&2 & exit 0"}, code: 0},
		{name: "cancelled", args: []string{"sh", "-c", "sleep 20 >&2 & wait"}, cancel: true, code: 128 + 15},
	}
}
