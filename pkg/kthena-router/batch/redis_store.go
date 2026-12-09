/*
Copyright The Volcano Authors.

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

package batch

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultKeyPrefix keeps every batch key in one Redis slot, which the scripts need.
const DefaultKeyPrefix = "kthena:batch:{b}:"

//go:embed scripts/*.lua
var scriptFS embed.FS

// listScan is how many index entries a listing reads at once after filtered files left its page short.
const listScan = 100

var (
	createFileScript  = mustLoadScript("create_file.lua")
	deleteFileScript  = mustLoadScript("delete_file.lua")
	claimVolumeScript = mustLoadScript("claim_volume.lua")
)

func mustLoadScript(name string) *redis.Script {
	src, err := scriptFS.ReadFile("scripts/" + name)
	if err != nil {
		panic(fmt.Sprintf("batch: cannot read %s: %v", name, err))
	}
	return redis.NewScript(string(src))
}

// RedisStore is the Redis implementation of Store.
type RedisStore struct {
	client *redis.Client
	// once sends a record write a single time, so a refusal from Redis proves that no record was stored.
	once   *redis.Client
	prefix string
	now    func() time.Time
}

var _ Store = (*RedisStore)(nil)

// NewRedisStore builds a store on an existing client; an empty prefix uses DefaultKeyPrefix.
func NewRedisStore(client *redis.Client, prefix string) *RedisStore {
	if prefix == "" {
		prefix = DefaultKeyPrefix
	}
	options := *client.Options()
	options.MaxRetries = -1
	// The copied options are normalized already, and NewClient normalizes them again.
	options.ReadTimeout = unnormalized(options.ReadTimeout)
	options.WriteTimeout = unnormalized(options.WriteTimeout)
	return &RedisStore{client: client, once: redis.NewClient(&options), prefix: prefix, now: time.Now}
}

// unnormalized turns a normalized go-redis timeout back into the value that normalizes to it.
func unnormalized(timeout time.Duration) time.Duration {
	switch timeout {
	case 0:
		// No timeout was asked for with -1.
		return -1
	case -1:
		// No deadline at all was asked for with -2.
		return -2
	default:
		return timeout
	}
}

func (s *RedisStore) fileKey(id string) string          { return s.prefix + "file:" + id }
func (s *RedisStore) fileRefsKey(id string) string      { return s.prefix + "fileref:" + id }
func (s *RedisStore) fileIndexKey(tenant string) string { return s.prefix + "idx:files:" + tenant }
func (s *RedisStore) volumeKey() string                 { return s.prefix + "volume" }

// ClaimVolume records volumeID as the volume of these records unless one is recorded, and returns the recorded one.
func (s *RedisStore) ClaimVolume(ctx context.Context, volumeID string) (string, error) {
	return claimVolumeScript.Run(ctx, s.client, []string{s.volumeKey()}, volumeID).Text()
}

// indexTime is the write time in microseconds, kept inside the second of created_at.
func (s *RedisStore) indexTime(createdAt int64) int64 {
	first := createdAt * 1e6
	return min(max(s.now().UnixMicro(), first), first+1e6-1)
}

// indexMember sorts by write time and then ID, so a page can start after any record, even a deleted one.
func indexMember(indexedAt int64, id string) string {
	return fmt.Sprintf("%020d:%s", indexedAt, id)
}

// fileRecord fills in what the store sets on a new file and returns its index member followed by its fields.
func (s *RedisStore) fileRecord(file *File) []any {
	if file.Status == "" {
		file.Status = FileUploaded
	}
	if file.CreatedAt == 0 {
		file.CreatedAt = s.now().Unix()
	}
	file.IndexedAt = s.indexTime(file.CreatedAt)
	return append([]any{indexMember(file.IndexedAt, file.ID)}, file.toHash()...)
}

// CreateFile stores a file record and indexes it for its tenant in one step.
func (s *RedisStore) CreateFile(ctx context.Context, file *File) error {
	if file == nil || file.ID == "" {
		return errors.New("batch: file id is required")
	}
	keys := []string{s.fileKey(file.ID), s.fileIndexKey(file.Tenant)}
	err := createFileScript.Run(ctx, s.once, keys, s.fileRecord(file)...).Err()
	if refused(err) {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	return err
}

// refusedReplies begin the errors Redis gives before it runs a command; a proxy can answer ERR after passing a write on.
var refusedReplies = []string{"OOM ", "READONLY ", "LOADING ", "BUSY ", "MISCONF ", "NOAUTH ", "NOPERM ", "WRONGTYPE ", "MASTERDOWN ", "CLUSTERDOWN ", "TRYAGAIN "}

// refused reports whether a write sent at most once surely stored no record: Redis turned it down, or it never left.
func refused(err error) bool {
	var reply redis.Error
	if errors.As(err, &reply) {
		for _, prefix := range refusedReplies {
			if strings.HasPrefix(reply.Error(), prefix) {
				return true
			}
		}
		return false
	}
	var dial *net.OpError
	return errors.Is(err, redis.ErrPoolTimeout) || errors.Is(err, redis.ErrClosed) || (errors.As(err, &dial) && dial.Op == "dial")
}

// GetFile returns one file record.
func (s *RedisStore) GetFile(ctx context.Context, id string) (*File, error) {
	raw, err := s.client.HGetAll(ctx, s.fileKey(id)).Result()
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, ErrNotFound
	}
	return fileFromHash(raw), nil
}

// DeleteFile marks the record deleted and says whether the bytes can be removed now.
func (s *RedisStore) DeleteFile(ctx context.Context, id string) (bool, error) {
	file, err := s.GetFile(ctx, id)
	if err != nil {
		return false, err
	}
	keys := []string{s.fileKey(id), s.fileRefsKey(id), s.fileIndexKey(file.Tenant)}
	res, err := deleteFileScript.Run(ctx, s.client, keys, indexMember(file.IndexedAt, file.ID)).Text()
	if err != nil {
		return false, err
	}
	if res == "NOT_FOUND" {
		return false, ErrNotFound
	}
	return res == "REMOVABLE", nil
}

// ListFiles returns one full page of at most maxPageSize files, reading on past deleted, expired and filtered-out files.
func (s *RedisStore) ListFiles(ctx context.Context, query FileQuery) ([]*File, bool, error) {
	index := s.fileIndexKey(query.Tenant)
	after := ""
	if query.After != "" {
		cursor, err := s.GetFile(ctx, query.After)
		if err != nil {
			return nil, false, err
		}
		if cursor.Tenant != query.Tenant {
			return nil, false, ErrNotFound
		}
		after = indexMember(cursor.IndexedAt, cursor.ID)
	}
	return readPage(ctx, s, index, after, query.Limit, query.Ascending, s.getFiles, func(file *File) bool {
		return !file.Deleted && !file.expired(query.Now) && (query.Purpose == "" || file.Purpose == query.Purpose)
	})
}

// readPage reads the index past after, keeps the records keep accepts until a page of limit is full, and tells whether more follow.
func readPage[T any](ctx context.Context, s *RedisStore, index, after string, limit int, ascending bool, get func(context.Context, []string) ([]T, error), keep func(T) bool) ([]T, bool, error) {
	limit = min(max(limit, 1), maxPageSize)
	page := make([]T, 0, min(limit, listScan))
	// One more than the page tells whether more records follow.
	want := limit + 1
	for {
		members, err := s.slice(ctx, index, after, want, ascending)
		if err != nil {
			return nil, false, err
		}
		found, err := get(ctx, members)
		if err != nil {
			return nil, false, err
		}
		for _, record := range found {
			if !keep(record) {
				continue
			}
			if len(page) == limit {
				return page, true, nil
			}
			page = append(page, record)
		}
		if len(members) < want {
			return page, false, nil
		}
		after = members[len(members)-1]
		want = max(want, listScan)
	}
}

// slice reads up to count index members that follow after in listing order.
func (s *RedisStore) slice(ctx context.Context, index, after string, count int, ascending bool) ([]string, error) {
	by := &redis.ZRangeBy{Min: "-", Max: "+", Count: int64(count)}
	if ascending {
		if after != "" {
			by.Min = "(" + after
		}
		return s.client.ZRangeByLex(ctx, index, by).Result()
	}
	if after != "" {
		by.Max = "(" + after
	}
	return s.client.ZRevRangeByLex(ctx, index, by).Result()
}

// getFiles reads the records of index members in one round trip, skipping any that are gone.
func (s *RedisStore) getFiles(ctx context.Context, members []string) ([]*File, error) {
	if len(members) == 0 {
		return nil, nil
	}
	pipe := s.client.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, 0, len(members))
	for _, member := range members {
		_, id, _ := strings.Cut(member, ":")
		cmds = append(cmds, pipe.HGetAll(ctx, s.fileKey(id)))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	files := make([]*File, 0, len(cmds))
	for _, cmd := range cmds {
		if raw := cmd.Val(); len(raw) > 0 {
			files = append(files, fileFromHash(raw))
		}
	}
	return files, nil
}

func (f *File) toHash() []any {
	deleted := "0"
	if f.Deleted {
		deleted = "1"
	}
	return []any{
		"v", recordVersion,
		"id", f.ID,
		"tenant", f.Tenant,
		"filename", f.Filename,
		"purpose", f.Purpose,
		"status", f.Status,
		"bytes", f.Bytes,
		"created_at", f.CreatedAt,
		"expires_at", f.ExpiresAt,
		"indexed_at", f.IndexedAt,
		"deleted", deleted,
	}
}

func fileFromHash(raw map[string]string) *File {
	return &File{
		ID:        raw["id"],
		Tenant:    raw["tenant"],
		Filename:  raw["filename"],
		Purpose:   raw["purpose"],
		Status:    raw["status"],
		Bytes:     parseInt(raw["bytes"]),
		CreatedAt: parseInt(raw["created_at"]),
		ExpiresAt: parseInt(raw["expires_at"]),
		IndexedAt: parseInt(raw["indexed_at"]),
		Deleted:   raw["deleted"] == "1",
	}
}

func parseInt(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
