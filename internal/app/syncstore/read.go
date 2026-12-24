// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package syncstore

import (
	"context"
	"errors"
	"strings"

	"github.com/altessa-s/rmcloud-go/internal/domain"
)

// Root reads the root pointer. A version that answered before is tried
// first. A 404 drops that version and tries the other path. When both
// paths are missing, the error is no root yet.
func (c *Client) Root(ctx context.Context) (domain.Root, error) {
	order := [2]domain.RootVersion{domain.RootV4, domain.RootV3}

	preferred, _ := c.cachedVersion() // none cached is "", which matches neither version: v4 is tried first
	if preferred == domain.RootV3 {
		order[0], order[1] = order[1], order[0]
	}

	for _, version := range order {
		root, err := c.rootAt(ctx, version)
		if err == nil || !isNotFound(err) {
			return root, err
		}

		if version == preferred {
			c.clearVersion(version)
		}
	}

	return domain.Root{}, domain.ErrNoRootYet
}

// rootAt reads the root of the given version.
func (c *Client) rootAt(ctx context.Context, version domain.RootVersion) (domain.Root, error) {
	u := c.hosts.Endpoints(ctx).Root(version)

	body, err := c.authorizedData(ctx, u, domain.RootHashName)
	if err != nil {
		return domain.Root{}, err
	}

	root, advisory, err := domain.ParseRoot(body)
	if err != nil {
		return domain.Root{}, err
	}

	c.storeVersion(version)
	c.note(advisory)

	return root, nil
}

// isNotFound reports whether err is a 404 answer.
func isNotFound(err error) bool {
	status, ok := errors.AsType[*domain.HTTPError](err)
	return ok && status.Status == domain.StatusNotFound
}

// Blob reads one object. verify checks the bytes against hash. A hash that
// is empty or not hex is refused before any request.
func (c *Client) Blob(ctx context.Context, hash, name string, verify bool) ([]byte, error) {
	if !domain.IsHash(hash) {
		return nil, domain.MissingHash(name)
	}

	u := c.hosts.Endpoints(ctx).Blob(hash)

	body, err := c.authorizedData(ctx, u, name)
	if err != nil {
		return nil, err
	}

	if verify {
		actual := domain.BlobHash(body)
		if !strings.EqualFold(actual, hash) {
			return nil, domain.HashMismatch(hash, actual)
		}
	}

	return body, nil
}

// BlobFile downloads one object to a temporary file. The caller owns a
// file that checks out. A failure removes the file.
func (c *Client) BlobFile(ctx context.Context, hash, name string, expecting int64, progress domain.Progress) (string, error) {
	if !domain.IsHash(hash) {
		return "", domain.MissingHash(name)
	}

	u := c.hosts.Endpoints(ctx).Blob(hash)

	path, err := c.download(ctx, u, name, expecting, progress)
	if err != nil {
		return "", err
	}

	digest, err := c.files.Digest(ctx, path)
	if err == nil && !strings.EqualFold(digest.SHA256, hash) {
		err = domain.HashMismatch(hash, digest.SHA256)
	}

	if err != nil {
		if removeErr := c.files.Remove(path); removeErr != nil {
			return "", errors.Join(err, removeErr)
		}

		return "", err
	}

	return path, nil
}

// Index reads an index by the hash the caller was given. The blob hash is
// not checked first: an index may be addressed by its node hash. An index
// whose count line disagrees with its records is kept and logged.
func (c *Client) Index(ctx context.Context, hash, name string) (domain.Index, error) {
	body, err := c.Blob(ctx, hash, name, false)
	if err != nil {
		return domain.Index{}, err
	}

	index, by, err := domain.DecodeIndex(body, hash)
	if err != nil {
		return domain.Index{}, err
	}

	if by == domain.ByNodeHash {
		c.logger().Debug("index is addressed by its node hash", "name", name)
	}

	if index.CountMismatch() {
		c.logger().Warn("index count line disagrees with its records",
			"name", name, "declared", *index.Declared, "records", len(index.Entries))
	}

	return index, nil
}

// RootIndex reads the root pointer and the index that pointer names. A
// root with an empty hash at generation 0 names no index, as rmfakecloud
// answers for an account that has never synced: the index is empty and
// nothing more is read. An empty hash at a later generation is refused as a
// missing hash.
func (c *Client) RootIndex(ctx context.Context) (domain.Root, domain.Index, error) {
	root, err := c.Root(ctx)
	if err != nil {
		return domain.Root{}, domain.Index{}, err
	}

	if root.Hash == "" && root.Generation == 0 {
		return root, domain.Index{}, nil
	}

	index, err := c.Index(ctx, root.Hash, domain.RootIndexName)
	if err != nil {
		return domain.Root{}, domain.Index{}, err
	}

	return root, index, nil
}
