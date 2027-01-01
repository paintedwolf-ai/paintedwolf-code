package browser

import (
	"errors"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// ShownDocument identifies the document the page's main frame shows. It changes when a
// navigation or reload replaces the document, and is empty when the browser names none.
func ShownDocument(page *rod.Page) (proto.NetworkLoaderID, error) {
	tree, err := proto.PageGetFrameTree{}.Call(page)
	if err != nil {
		return "", err
	}
	if tree.FrameTree == nil || tree.FrameTree.Frame == nil {
		return "", nil
	}
	return tree.FrameTree.Frame.LoaderID, nil
}

// onOneDocument repeats read until the page shows the same document before and after it,
// so what it collects never mixes two. The page's context bounds the repeats.
func onOneDocument(page *rod.Page, read func() error) error {
	for {
		before, err := ShownDocument(page)
		if err != nil {
			return err
		}
		readErr := read()
		after, err := ShownDocument(page)
		if err != nil {
			return errors.Join(readErr, err)
		}
		if after == before {
			return readErr
		}
	}
}

// findOnOneDocument looks for a step's target until the page shows the same document after
// finding it as before, and returns that document. find reports whether there is a target.
func findOnOneDocument(page *rod.Page, opts map[string]any, find func() (bool, error)) (proto.NetworkLoaderID, bool, error) {
	started := time.Now()
	for {
		document, err := ShownDocument(page)
		if err != nil {
			return "", false, err
		}
		if found, err := find(); err != nil || !found {
			return "", false, err
		}
		shown, err := ShownDocument(page)
		if err != nil {
			return "", false, err
		}
		if shown == document {
			return document, true, nil
		}
		opts["waited_ms"] = time.Since(started).Milliseconds()
	}
}

// inputSentError is a step's failure after input had already gone to the page, which may
// have acted on it.
type inputSentError struct{ error }

func (e inputSentError) Unwrap() error { return e.error }

func inputSent(err error) error {
	if err == nil {
		return nil
	}
	return inputSentError{err}
}

var errDocumentReplaced = errors.New("the page moved to another document before the step was finished")

// requireDocument refuses to send the rest of a step to a document it was not aimed at.
func requireDocument(page *rod.Page, want proto.NetworkLoaderID) error {
	shown, err := ShownDocument(page)
	if err == nil && shown != want {
		err = errDocumentReplaced
	}
	return err
}
