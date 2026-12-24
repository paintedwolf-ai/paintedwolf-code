package curl

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// fileOperand is an option value that names a file. Only parseOptions makes
// one, which also enters it into path review, and the transfer opens files
// only through one. field keeps the marker of a missing database name.
type fileOperand struct {
	field commandprogram.Field
	write bool
}

// path is the named file, or "" when the option is absent or empty.
func (f *fileOperand) path() string {
	if f == nil {
		return ""
	}
	return f.field.Value
}

// inlineOrFile is a value written in the command or, when file is set, the
// contents of a file.
type inlineOrFile struct {
	text string
	file *fileOperand
}

func (o *options) addFile(field commandprogram.Field, write bool) *fileOperand {
	file := &fileOperand{field: field, write: write}
	o.files = append(o.files, file)
	return file
}

// setFile fills a single-valued option, whose last value wins.
func (o *options) setFile(slot **fileOperand, field commandprogram.Field, write bool) {
	o.files = slices.DeleteFunc(o.files, func(f *fileOperand) bool { return f == *slot })
	*slot = o.addFile(field, write)
}

// atFile reads the @FILE form of a data value.
func (o *options) atFile(field commandprogram.Field) inlineOrFile {
	if !strings.HasPrefix(field.Value, "@") {
		return inlineOrFile{text: field.Value}
	}
	return inlineOrFile{file: o.addFile(field.SliceFrom(1), false)}
}

// urlencodeValue reads a --data-urlencode value: @file or name@file, where @
// comes before any =, reads a file and keeps the name as its text.
func (o *options) urlencodeValue(field commandprogram.Field) inlineOrFile {
	eq, at := strings.IndexByte(field.Value, '='), strings.IndexByte(field.Value, '@')
	if at < 0 || eq >= 0 && eq < at {
		return inlineOrFile{text: field.Value}
	}
	return inlineOrFile{text: field.Value[:at], file: o.addFile(field.SliceFrom(at+1), false)}
}

// cookieValue reads a -b value: NAME=VALUE pairs or a cookie file.
func (o *options) cookieValue(field commandprogram.Field) inlineOrFile {
	if strings.Contains(field.Value, "=") {
		return inlineOrFile{text: field.Value}
	}
	return inlineOrFile{file: o.addFile(field, false)}
}

// formPart is one -F part. text is the value as written after NAME=.
type formPart struct {
	name string
	inlineOrFile
	// upload sends the file itself; otherwise its contents are the value.
	upload bool
	// attributes are the ;type= and ;filename= of an upload.
	attributes map[string]string
}

var formAttributes = map[string]string{"type": "content_type", "filename": "filename"}

func (o *options) formValue(field commandprogram.Field) (formPart, error) {
	name, value, ok := strings.Cut(field.Value, "=")
	if !ok || name == "" {
		return formPart{}, usage(field.Value, "a form part as name=value, name=@file or name=<file")
	}
	part := formPart{name: name, inlineOrFile: inlineOrFile{text: value}}
	part.upload = strings.HasPrefix(value, "@")
	if !part.upload && !strings.HasPrefix(value, "<") {
		return part, nil
	}
	file := field.SliceFrom(len(name) + 2)
	if part.upload {
		words := strings.Split(file.Value, ";")
		file.Value = words[0]
		part.attributes = map[string]string{}
		for _, word := range words[1:] {
			key, attribute, _ := strings.Cut(word, "=")
			if formAttributes[key] == "" {
				return formPart{}, usage(word, "type= or filename= form part attributes")
			}
			part.attributes[formAttributes[key]] = attribute
		}
	}
	part.file = o.addFile(file, false)
	return part, nil
}

// pathTargets are the files the transfer reads and writes, for path review.
func (o *options) pathTargets() []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	for _, file := range o.files {
		if file.path() != "/dev/null" || projectpaths.MissingDatabaseNamespace(file.field) {
			projectpaths.AddFileTarget(&targets, file.field, file.write)
		}
	}
	return targets
}
