package cli

func descendantOutputCases() []descendantOutputCase {
	return []descendantOutputCase{
		{name: "exited", args: []string{"cmd", "/c", "start /b ping -n 20 127.0.0.1 1>&2 & exit 0"}, code: 0},
		{name: "cancelled", args: []string{"cmd", "/c", "start /b ping -n 20 127.0.0.1 1>&2 & ping -n 20 127.0.0.1 >nul"}, cancel: true, code: 1},
	}
}
