package ops

import "io/fs"

// openNoFollow has no equivalent here; links are only recognized before a file is opened.
const openNoFollow = 0

// chmodCacheDir does nothing: os.Chmod could only change the read-only attribute.
func chmodCacheDir(string) error { return nil }

// ownedByUser relies on the access control of the profile directory.
func ownedByUser(fs.FileInfo) bool { return true }
