package urnettools

import "os"

func prepareUninstall(Provider) (func(string) error, func(string) error, func(), error) {
	return os.Remove, os.RemoveAll, func() {}, nil
}
