package web

import (
	"errors"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// ErrServing is returned when another kode web of the user serves the page already.
var ErrServing = errors.New("kode web runs already")

// serving is what the one that serves says of itself.
type serving struct {
	Address string `json:"address"` // that people open
}

func (d *Door) servingPath() string { return filepath.Join(d.dir, "serving.json") }

// Serving keeps the page to this process until release. With ErrServing another one has it,
// and at is the address that people open there, "" while that is being chosen.
func (d *Door) Serving() (at string, release func(), err error) {
	unlock, err := config.TryLockFile(filepath.Join(d.dir, "serving"))
	if errors.Is(err, config.ErrLocked) {
		var other serving
		if err := readState(d.servingPath(), &other); err != nil {
			return "", nil, err
		}
		return other.Address, nil, ErrServing
	}
	if err != nil {
		return "", nil, err
	}
	if err := d.ServesAt(""); err != nil {
		unlock()
		return "", nil, err
	}
	return "", unlock, nil
}

// At is the address under which a process serves the page, "" for none yet.
func (d *Door) At() string {
	var now serving
	if !config.IsLocked(filepath.Join(d.dir, "serving")) || readState(d.servingPath(), &now) != nil {
		return ""
	}
	return now.Address
}

// ServesAt notes the address under which this process serves the page, for others that make
// a code for it.
func (d *Door) ServesAt(address string) error {
	return writeState(d.servingPath(), serving{Address: address})
}

// Address is the first address of those that a server answers under which people open.
func Address(listen string, urls ...string) string {
	for _, address := range urls {
		if o, err := parseOrigin(address); err == nil {
			return o.String()
		}
	}
	if all := originsOf(listen); len(all) > 0 {
		return all[0].String()
	}
	return ""
}
