/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package imagehandler

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/openshift/assisted-image-service/pkg/isoeditor"
)

// imageFile is the http.File use in imageFileSystem.
//
// The instance registered in imageFileSystem.images is shared by every request
// for that image. Only a per-request copy of it may be initialized, so any
// field added here must be safe to copy by value.
type imageFile struct {
	name            string
	size            int64
	arch            string
	stream          string
	ignitionContent []byte
	imageReader     isoeditor.ImageReader
	initramfs       bool
	kernel          bool
}

// file interface implementation

var _ fs.File = &imageFile{}

// Init opens a reader over the base image. It must only ever be called on a
// per-request copy of an imageFile, never on the instance shared via
// imageFileSystem.images: initializing twice would overwrite the reader of an
// in-flight request and leak its file descriptor, so that is refused here
// rather than left to the caller.
func (f *imageFile) Init(inputFile baseFile) error {
	if f.imageReader != nil {
		return fmt.Errorf("image file %s is already initialized", f.name)
	}

	ignition := &isoeditor.IgnitionContent{Config: f.ignitionContent}
	reader, err := inputFile.InsertIgnition(ignition)
	if err != nil {
		return err
	}
	f.imageReader = reader

	if f.initramfs {
		// The size is only known once the ignition archive has been appended.
		size, err := reader.Seek(0, io.SeekEnd)
		if err == nil {
			f.size = size
			_, err = reader.Seek(0, io.SeekStart)
		}
		if err != nil {
			return errors.Join(err, f.Close())
		}
	}
	return nil
}

func (f *imageFile) Write(p []byte) (n int, err error) { return 0, notImplementedFn("Write") }
func (f *imageFile) Stat() (fs.FileInfo, error)        { return fs.FileInfo(f), nil }
func (f *imageFile) Close() error {
	err := f.imageReader.Close()
	f.imageReader = nil
	return err
}
func (f *imageFile) Readdir(count int) ([]fs.FileInfo, error) { return []fs.FileInfo{}, nil }
func (f *imageFile) Read(p []byte) (n int, err error)         { return f.imageReader.Read(p) }
func (f *imageFile) Seek(offset int64, whence int) (int64, error) {
	return f.imageReader.Seek(offset, whence)
}

// fileInfo interface implementation

var _ fs.FileInfo = &imageFile{}

func (i *imageFile) Name() string       { return i.name }
func (i *imageFile) Size() int64        { return i.size }
func (i *imageFile) Mode() fs.FileMode  { return 0444 }
func (i *imageFile) ModTime() time.Time { return time.Now() }
func (i *imageFile) IsDir() bool        { return false }
func (i *imageFile) Sys() interface{}   { return nil }
