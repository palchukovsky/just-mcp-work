// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/errors-go.yml. It is parsed by Semgrep and never
// compiled.

package fixture

func discardedErrors(f *File, items []Item) {
	// ruleid: discarded-error
	_ = work()
	// ruleid: discarded-error
	_ = f.Write(data)
	// ruleid: discarded-error
	_ = f.Sync()
	// ruleid: discarded-error
	_ = pkg.Remove(path, 0)
	// ruleid: discarded-error
	_, _ = work()
	// ruleid: discarded-error
	_, _ = f.Write(data)
	for _, item := range items {
		// ruleid: discarded-error
		_ = item.Run()
	}
	func() {
		// ruleid: discarded-error
		_ = work()
	}()
}

func allowedAssignments(f *File, ch chan int) error {
	// A blank assignment of a direct Close call is the documented carve-out.
	// ok: discarded-error
	_ = f.Close()
	// ok: discarded-error
	_ = a.b.Close()
	// ok: discarded-error
	defer f.Close()
	// ok: discarded-error
	value, _ := work()
	// ok: discarded-error
	value, _ = work()
	// ok: discarded-error
	_, err := work()
	// ok: discarded-error
	err = work()
	// ok: discarded-error
	_ = value
	// ok: discarded-error
	_ = <-ch
	// ok: discarded-error
	_ = f.Closer
	return err
}

func droppedOnReturn() (*Result, error) {
	err := work()
	// ruleid: error-dropped-on-return
	if err != nil {
		return nil
	}
	return nil, nil
}

func droppedOnBareReturn() {
	err := work()
	// ruleid: error-dropped-on-return
	if err != nil {
		return
	}
}

func keptOnReturn() (*Result, error) {
	err := work()
	// ok: error-dropped-on-return
	if err != nil {
		return nil, err
	}
	// ok: error-dropped-on-return
	if err != nil {
		return nil, fmt.Errorf("work: %w", err)
	}
	// ok: error-dropped-on-return
	if err != nil {
		return err
	}
	// ok: error-dropped-on-return
	if err == nil {
		return nil
	}
	// ok: error-dropped-on-return
	if other != nil {
		return nil
	}
	return nil, nil
}
