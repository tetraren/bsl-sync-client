package syncclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	batchMagic          = "BSL1"
	maxBatchFiles       = 128
	legacyBatchFileSize = 64 << 10
	maxBatchFileSize    = 1 << 20
	maxBatchBytes       = 4 << 20
	maxBatchBody        = 5 << 20
)

func uploadGroups(files []batchChange, p plan) [][]batchChange {
	fileLimit := min(p.BatchMaxFileBytes, maxBatchFileSize)
	if fileLimit <= 0 {
		fileLimit = legacyBatchFileSize
	}
	var groups [][]batchChange
	var small []batchChange
	var total int64
	for _, file := range files {
		if !p.BatchUpload || file.Size > fileLimit {
			groups = append(groups, []batchChange{file})
			continue
		}
		if len(small) == maxBatchFiles || total+file.Size > maxBatchBytes {
			groups = append(groups, small)
			small, total = nil, 0
		}
		small = append(small, file)
		total += file.Size
	}
	if len(small) > 0 {
		groups = append(groups, small)
	}
	return groups
}

func compressBatch(ctx context.Context, root *os.Root, files []batchChange) ([]byte, error) {
	var buffer bytes.Buffer
	encoder, err := uploadEncoder(&buffer)
	if err != nil {
		return nil, err
	}
	err = errors.Join(writeBatch(ctx, root, files, encoder), encoder.Close())
	if err != nil {
		return nil, err
	}
	if buffer.Len() > maxBatchBody {
		return nil, errors.New("сжатый пакет превышает лимит передачи")
	}
	return buffer.Bytes(), nil
}

func writeBatch(ctx context.Context, root *os.Root, files []batchChange, w io.Writer) error {
	var header [6]byte
	copy(header[:4], batchMagic)
	binary.BigEndian.PutUint16(header[4:], uint16(len(files)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	for _, file := range files {
		binary.BigEndian.PutUint16(header[:2], uint16(len(file.Path)))
		binary.BigEndian.PutUint32(header[2:], uint32(file.Size))
		if _, err := w.Write(header[:]); err != nil {
			return err
		}
		if _, err := io.WriteString(w, file.Path); err != nil {
			return err
		}
		if err := writeUploadFile(ctx, root, file, w); err != nil {
			return fmt.Errorf("%s: %w", file.Path, err)
		}
	}
	return nil
}

func (a api) sendUploadGroup(ctx context.Context, root *os.Root, project, planID string, group []batchChange) error {
	if len(group) == 1 {
		file := group[0]
		data, err := compressFile(ctx, root, file)
		if err == nil {
			err = a.upload(ctx, project, planID, file.Path, data)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", file.Path, err)
		}
		return nil
	}
	data, err := compressBatch(ctx, root, group)
	if err == nil {
		err = a.uploadBatch(ctx, project, planID, data)
	}
	if err != nil {
		return fmt.Errorf("пакет из %d файлов: %w", len(group), err)
	}
	return nil
}
