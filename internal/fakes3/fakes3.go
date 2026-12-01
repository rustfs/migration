// Package fakes3 is an httptest S3 stand-in used by integration tests.
// It speaks enough of the path-style protocol for aws-sdk-go-v2.
package fakes3

import (
	"crypto/md5"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type Metadata struct {
	CacheControl       string
	ContentDisposition string
	ContentEncoding    string
	ContentLanguage    string
	ContentType        string
	Expires            string
	Metadata           map[string]string
}

type object struct {
	body []byte
	etag string
	lm   time.Time
	meta Metadata
}

type Server struct {
	*httptest.Server

	mu                   sync.Mutex
	buckets              map[string]map[string]*object
	created              map[string]time.Time
	multipart            map[string]map[int][]byte
	uploadBucket         map[string]string
	uploadKey            map[string]string
	uploadMeta           map[string]Metadata
	nextUploadID         int
	deleteCalls          int
	copyCalls            int
	putCalls             map[string]int
	completeCalls        map[string]int
	failPartUploads      int
	failAborts           int
	blockGetsUntilCancel bool
	getStarted           chan struct{}

	getDelay     time.Duration
	getInFlight  int
	getMax       int
	partGoal     int
	partsReady   chan struct{}
	partInFlight int
	partMax      int
	headDelay    time.Duration
	headInFlight int
	headMax      int
}

func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{
		buckets:       map[string]map[string]*object{},
		created:       map[string]time.Time{},
		multipart:     map[string]map[int][]byte{},
		uploadBucket:  map[string]string{},
		uploadKey:     map[string]string{},
		uploadMeta:    map[string]Metadata{},
		putCalls:      map[string]int{},
		completeCalls: map[string]int{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

func NewWithObjects(t *testing.T, bucket string, objects map[string][]byte, lm time.Time) *Server {
	t.Helper()
	s := New(t)
	for key, value := range objects {
		s.Put(bucket, key, value, lm, Metadata{
			ContentType: "application/test",
			Metadata:    map[string]string{"origin": "old"},
		})
	}
	return s
}

func (s *Server) Put(bucket, key string, body []byte, lm time.Time, meta Metadata) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureBucketLocked(bucket)
	if meta.Metadata == nil {
		meta.Metadata = map[string]string{}
	}
	if meta.ContentType == "" {
		meta.ContentType = "application/octet-stream"
	}
	s.buckets[bucket][key] = &object{
		body: append([]byte(nil), body...),
		etag: md5hex(body),
		lm:   lm,
		meta: meta,
	}
}

// SetGetDelay sleeps inside each GetObject so tests can observe overlap.
func (s *Server) SetGetDelay(d time.Duration) {
	s.mu.Lock()
	s.getDelay = d
	s.mu.Unlock()
}

// RequireConcurrentParts holds the first UploadPart requests until n are in
// flight together. Subsequent requests proceed normally.
func (s *Server) RequireConcurrentParts(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.partGoal = n
	s.partsReady = make(chan struct{})
}

// SetHeadDelay sleeps inside each HeadObject so tests can observe overlap.
func (s *Server) SetHeadDelay(d time.Duration) {
	s.mu.Lock()
	s.headDelay = d
	s.mu.Unlock()
}

// MaxGetInFlight is the highest number of GetObject calls that overlapped.
func (s *Server) MaxGetInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getMax
}

// MaxPartInFlight is the highest number of UploadPart calls that overlapped.
func (s *Server) MaxPartInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.partMax
}

// MaxHeadInFlight is the highest number of HeadObject calls that overlapped.
func (s *Server) MaxHeadInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headMax
}

func (s *Server) enterFlight(delay *time.Duration, cur, max *int) func() {
	s.mu.Lock()
	*cur++
	if *cur > *max {
		*max = *cur
	}
	d := *delay
	s.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
	return func() {
		s.mu.Lock()
		*cur--
		s.mu.Unlock()
	}
}

func (s *Server) DeleteKey(bucket, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.buckets[bucket]; ok {
		delete(b, key)
	}
}

func (s *Server) Object(bucket, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[bucket]
	if !ok {
		return nil, false
	}
	obj, ok := b[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), obj.body...), true
}

func (s *Server) ObjectMetadata(bucket, key string) (Metadata, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[bucket]
	if !ok {
		return Metadata{}, false
	}
	obj, ok := b[key]
	if !ok {
		return Metadata{}, false
	}
	meta := obj.meta
	if meta.Metadata != nil {
		meta.Metadata = copyMap(meta.Metadata)
	}
	return meta, true
}

func (s *Server) DeleteObjectCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteCalls
}

func (s *Server) CopyObjectCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.copyCalls
}

func (s *Server) PutObjectCalls(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putCalls[key]
}

func (s *Server) CompleteMultipartCalls(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.completeCalls[key]
}

func (s *Server) SetFailPartUploads(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failPartUploads = n
}

// BlockGetsUntilCancel makes GetObject wait until the caller cancels the
// request context. started is closed when the first blocked GET is entered.
func (s *Server) BlockGetsUntilCancel(started chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockGetsUntilCancel = true
	s.getStarted = started
}

// StopBlockingGets lets later GetObject calls complete normally.
func (s *Server) StopBlockingGets() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockGetsUntilCancel = false
	s.getStarted = nil
}

// SetFailAborts makes the next n AbortMultipartUpload calls return 404
// NoSuchUpload. The count is decremented on each abort.
func (s *Server) SetFailAborts(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failAborts = n
}

func (s *Server) ensureBucketLocked(name string) {
	if _, ok := s.buckets[name]; !ok {
		s.buckets[name] = map[string]*object{}
		s.created[name] = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	bucket, key := parsePath(r.URL.Path)
	q := r.URL.Query()

	if r.Header.Get("X-Amz-Copy-Source") != "" {
		s.mu.Lock()
		s.copyCalls++
		s.mu.Unlock()
	}
	if r.Method == http.MethodDelete && q.Get("uploadId") == "" {
		s.mu.Lock()
		s.deleteCalls++
		s.mu.Unlock()
	}

	switch {
	case r.Method == http.MethodGet && bucket == "" && key == "":
		s.listBuckets(w)
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		s.listObjects(w, r, bucket)
	case r.Method == http.MethodHead && key == "":
		s.headBucket(w, bucket)
	case r.Method == http.MethodPut && key == "" && q.Get("partNumber") == "":
		s.createBucket(w, bucket)
	case r.Method == http.MethodHead:
		s.headObject(w, r, bucket, key)
	case r.Method == http.MethodGet:
		s.getObject(w, r, bucket, key)
	case r.Method == http.MethodPut && q.Get("partNumber") != "" && q.Get("uploadId") != "":
		s.uploadPart(w, r, key, q)
	case r.Method == http.MethodPut:
		s.putObject(w, r, bucket, key)
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.createMultipart(w, r, bucket, key)
	case r.Method == http.MethodPost && q.Get("uploadId") != "":
		s.completeMultipart(w, r, bucket, key, q.Get("uploadId"))
	case r.Method == http.MethodDelete && q.Get("uploadId") != "":
		s.abortMultipart(w, q.Get("uploadId"))
	default:
		http.Error(w, "unsupported", http.StatusBadRequest)
	}
}

func (s *Server) listBuckets(w http.ResponseWriter) {
	s.mu.Lock()
	names := make([]string, 0, len(s.buckets))
	for name := range s.buckets {
		names = append(names, name)
	}
	sort.Strings(names)
	created := make(map[string]time.Time, len(s.created))
	for k, v := range s.created {
		created[k] = v
	}
	s.mu.Unlock()

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	b.WriteString(`<Owner><ID>fake</ID><DisplayName>fake</DisplayName></Owner><Buckets>`)
	for _, name := range names {
		cd := created[name].UTC().Format(time.RFC3339)
		b.WriteString(`<Bucket><Name>` + xmlEscape(name) + `</Name><CreationDate>` + cd + `</CreationDate></Bucket>`)
	}
	b.WriteString(`</Buckets></ListAllMyBucketsResult>`)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) headBucket(w http.ResponseWriter, bucket string) {
	s.mu.Lock()
	_, ok := s.buckets[bucket]
	s.mu.Unlock()
	if !ok {
		writeNotFound(w, "NotFound", "The specified bucket does not exist")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) createBucket(w http.ResponseWriter, bucket string) {
	s.mu.Lock()
	s.ensureBucketLocked(bucket)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (s *Server) listObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bkt, ok := s.buckets[bucket]
	if !ok {
		writeNotFound(w, "NoSuchBucket", "The specified bucket does not exist")
		return
	}
	keys := make([]string, 0, len(bkt))
	for key := range bkt {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	q := r.URL.Query()
	maxKeys := 1000
	if rawMax := q.Get("max-keys"); rawMax != "" {
		if parsed, err := strconv.Atoi(rawMax); err == nil && parsed >= 0 {
			maxKeys = parsed
		}
	}
	startIdx := 0
	if tok := q.Get("continuation-token"); tok != "" {
		afterKey, err := url.QueryUnescape(strings.TrimPrefix(tok, "tok:"))
		if err != nil {
			http.Error(w, "invalid continuation-token", http.StatusBadRequest)
			return
		}
		startIdx = sort.Search(len(keys), func(i int) bool { return keys[i] > afterKey })
	}

	pageKeys := keys[startIdx:]
	isTruncated := false
	nextToken := ""
	if maxKeys == 0 {
		pageKeys = nil
	} else if len(pageKeys) > maxKeys {
		isTruncated = true
		pageKeys = pageKeys[:maxKeys]
		if len(pageKeys) > 0 {
			nextToken = "tok:" + url.QueryEscape(pageKeys[len(pageKeys)-1])
		}
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	b.WriteString(`<Name>` + xmlEscape(bucket) + `</Name><Prefix></Prefix><KeyCount>` + strconv.Itoa(len(pageKeys)) + `</KeyCount><MaxKeys>` + strconv.Itoa(maxKeys) + `</MaxKeys><IsTruncated>` + strconv.FormatBool(isTruncated) + `</IsTruncated>`)
	if isTruncated {
		b.WriteString(`<NextContinuationToken>` + xmlEscape(nextToken) + `</NextContinuationToken>`)
	}
	if q.Get("encoding-type") == "url" {
		b.WriteString(`<EncodingType>url</EncodingType>`)
	}
	for _, key := range pageKeys {
		obj := bkt[key]
		encodedKey := key
		if q.Get("encoding-type") == "url" {
			encodedKey = strings.ReplaceAll(url.PathEscape(key), "+", "%2B")
		}
		b.WriteString(`<Contents><Key>` + xmlEscape(encodedKey) + `</Key>`)
		b.WriteString(`<LastModified>` + obj.lm.UTC().Format(time.RFC3339) + `</LastModified>`)
		b.WriteString(`<ETag>"` + obj.etag + `"</ETag>`)
		b.WriteString(`<Size>` + strconv.Itoa(len(obj.body)) + `</Size><StorageClass>STANDARD</StorageClass></Contents>`)
	}
	b.WriteString(`</ListBucketResult>`)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) headObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	release := s.enterFlight(&s.headDelay, &s.headInFlight, &s.headMax)
	defer release()

	s.mu.Lock()
	bkt, ok := s.buckets[bucket]
	var obj *object
	if ok {
		obj, ok = bkt[key]
	}
	s.mu.Unlock()
	if !ok || obj == nil {
		writeNoSuchKey(w)
		return
	}
	if !matchCondition(w, r, obj.etag) {
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
	w.Header().Set("ETag", `"`+obj.etag+`"`)
	w.Header().Set("Last-Modified", obj.lm.UTC().Format(http.TimeFormat))
	writeMetadataHeaders(w, obj.meta)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) abortMultipart(w http.ResponseWriter, uploadID string) {
	s.mu.Lock()
	fail := s.failAborts > 0
	if fail {
		s.failAborts--
	} else {
		delete(s.multipart, uploadID)
		delete(s.uploadMeta, uploadID)
		delete(s.uploadBucket, uploadID)
		delete(s.uploadKey, uploadID)
	}
	s.mu.Unlock()
	if fail {
		writeNotFound(w, "NoSuchUpload", "The specified upload does not exist.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if s.waitUntilGetCanceled(r) {
		return
	}
	release := s.enterFlight(&s.getDelay, &s.getInFlight, &s.getMax)
	defer release()

	s.mu.Lock()
	bkt, ok := s.buckets[bucket]
	var obj *object
	if ok {
		obj, ok = bkt[key]
	}
	s.mu.Unlock()
	if !ok || obj == nil {
		writeNoSuchKey(w)
		return
	}
	value := obj.body
	if !matchCondition(w, r, obj.etag) {
		return
	}
	start, end := int64(0), int64(len(value)-1)
	partial := r.Header.Get("Range") != ""
	if partial {
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || start < 0 || end >= int64(len(value)) || start > end {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(value)))
	}
	chunk := value[start : end+1]
	w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
	w.Header().Set("ETag", `"`+obj.etag+`"`)
	w.Header().Set("Last-Modified", obj.lm.UTC().Format(http.TimeFormat))
	writeMetadataHeaders(w, obj.meta)
	if partial {
		w.WriteHeader(http.StatusPartialContent)
	}
	_, _ = w.Write(chunk)
}

// waitUntilGetCanceled reports whether this GET was held until the client
// went away. The handler writes nothing so the SDK surfaces the cancel.
func (s *Server) waitUntilGetCanceled(r *http.Request) bool {
	s.mu.Lock()
	block := s.blockGetsUntilCancel
	started := s.getStarted
	if started != nil {
		s.getStarted = nil
	}
	s.mu.Unlock()
	if !block {
		return false
	}
	if started != nil {
		close(started)
	}
	<-r.Context().Done()
	return true
}

func (s *Server) putObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.ensureBucketLocked(bucket)
	if _, exists := s.buckets[bucket][key]; exists && r.Header.Get("If-None-Match") == "*" {
		s.mu.Unlock()
		writePreconditionFailed(w)
		return
	}
	s.buckets[bucket][key] = &object{
		body: body,
		etag: md5hex(body),
		lm:   time.Date(2026, 5, 24, 11, 0, 0, 0, time.UTC),
		meta: readMetadataHeaders(r),
	}
	s.putCalls[key]++
	s.mu.Unlock()
	w.Header().Set("ETag", `"`+md5hex(body)+`"`)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) createMultipart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	s.mu.Lock()
	s.nextUploadID++
	uploadID := fmt.Sprintf("upload-%d-%s", s.nextUploadID, key)
	s.multipart[uploadID] = map[int][]byte{}
	s.uploadMeta[uploadID] = readMetadataHeaders(r)
	s.uploadBucket[uploadID] = bucket
	s.uploadKey[uploadID] = key
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, xmlEscape(bucket), xmlEscape(key), uploadID)
}

func (s *Server) uploadPart(w http.ResponseWriter, r *http.Request, key string, q url.Values) {
	s.mu.Lock()
	s.partInFlight++
	s.partMax = max(s.partMax, s.partInFlight)
	ready := s.partsReady
	if ready != nil && s.partInFlight >= s.partGoal {
		close(ready)
		s.partsReady = nil
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.partInFlight--
		s.mu.Unlock()
	}()

	if ready != nil {
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		case <-timer.C:
			http.Error(w, "timed out waiting for concurrent UploadPart requests", http.StatusBadRequest)
			return
		}
	}

	body, _ := io.ReadAll(r.Body)
	partNumber, _ := strconv.Atoi(q.Get("partNumber"))
	uploadID := q.Get("uploadId")
	s.mu.Lock()
	if s.failPartUploads > 0 {
		s.failPartUploads--
		s.mu.Unlock()
		http.Error(w, "injected failure", http.StatusInternalServerError)
		return
	}
	if _, ok := s.multipart[uploadID]; !ok {
		s.mu.Unlock()
		http.Error(w, "no such upload", http.StatusNotFound)
		return
	}
	s.multipart[uploadID][partNumber] = body
	s.mu.Unlock()
	w.Header().Set("ETag", `"`+md5hex(body)+`"`)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) completeMultipart(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	var manifest struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&manifest); err != nil {
		http.Error(w, "bad manifest", 400)
		return
	}
	s.mu.Lock()
	parts, exists := s.multipart[uploadID]
	if !exists {
		s.mu.Unlock()
		writeNotFound(w, "NoSuchUpload", "missing upload")
		return
	}
	if len(manifest.Parts) != len(parts) {
		s.mu.Unlock()
		http.Error(w, "missing parts", 400)
		return
	}
	for i, p := range manifest.Parts {
		if p.PartNumber != i+1 || strings.Trim(p.ETag, `"`) != md5hex(parts[p.PartNumber]) {
			s.mu.Unlock()
			http.Error(w, "invalid part", 400)
			return
		}
	}
	nums := make([]int, 0, len(parts))
	for num := range parts {
		nums = append(nums, num)
	}
	sort.Ints(nums)
	var body []byte
	for _, num := range nums {
		body = append(body, parts[num]...)
	}
	s.ensureBucketLocked(bucket)
	if _, exists := s.buckets[bucket][key]; exists && r.Header.Get("If-None-Match") == "*" {
		s.mu.Unlock()
		writePreconditionFailed(w)
		return
	}
	etag := fmt.Sprintf("%s-%d", md5hex(body), len(nums))
	s.buckets[bucket][key] = &object{
		body: body,
		etag: etag,
		lm:   time.Date(2026, 5, 24, 11, 0, 0, 0, time.UTC),
		meta: s.uploadMeta[uploadID],
	}
	s.completeCalls[key]++
	delete(s.multipart, uploadID)
	delete(s.uploadMeta, uploadID)
	delete(s.uploadBucket, uploadID)
	delete(s.uploadKey, uploadID)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><ETag>"%s"</ETag></CompleteMultipartUploadResult>`, xmlEscape(bucket), xmlEscape(key), etag)
}

func parsePath(rawPath string) (bucket, key string) {
	clean := strings.TrimPrefix(rawPath, "/")
	if clean == "" {
		return "", ""
	}
	bucket, rest, found := strings.Cut(clean, "/")
	if !found {
		return bucket, ""
	}
	return bucket, rest
}

func writeNoSuchKey(w http.ResponseWriter) {
	writeNotFound(w, "NoSuchKey", "The specified key does not exist.")
}

func writeNotFound(w http.ResponseWriter, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, xmlEscape(msg))
}

func md5hex(value []byte) string {
	sum := md5.Sum(value)
	return fmt.Sprintf("%x", sum)
}

func writeMetadataHeaders(w http.ResponseWriter, meta Metadata) {
	if meta.CacheControl != "" {
		w.Header().Set("Cache-Control", meta.CacheControl)
	}
	if meta.ContentDisposition != "" {
		w.Header().Set("Content-Disposition", meta.ContentDisposition)
	}
	if meta.ContentEncoding != "" {
		w.Header().Set("Content-Encoding", meta.ContentEncoding)
	}
	if meta.ContentLanguage != "" {
		w.Header().Set("Content-Language", meta.ContentLanguage)
	}
	if meta.ContentType != "" {
		w.Header().Set("Content-Type", meta.ContentType)
	}
	if meta.Expires != "" {
		w.Header().Set("Expires", meta.Expires)
	}
	for key, value := range meta.Metadata {
		w.Header().Set("X-Amz-Meta-"+key, value)
	}
}

func readMetadataHeaders(r *http.Request) Metadata {
	meta := Metadata{
		CacheControl:       r.Header.Get("Cache-Control"),
		ContentDisposition: r.Header.Get("Content-Disposition"),
		ContentEncoding:    r.Header.Get("Content-Encoding"),
		ContentLanguage:    r.Header.Get("Content-Language"),
		ContentType:        r.Header.Get("Content-Type"),
		Expires:            r.Header.Get("Expires"),
		Metadata:           map[string]string{},
	}
	if meta.ContentType == "" {
		meta.ContentType = "application/octet-stream"
	}
	for key, values := range r.Header {
		if !strings.HasPrefix(strings.ToLower(key), "x-amz-meta-") || len(values) == 0 {
			continue
		}
		metaKey := strings.TrimPrefix(strings.ToLower(key), "x-amz-meta-")
		meta.Metadata[metaKey] = values[0]
	}
	return meta
}

func copyMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func xmlEscape(s string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;")
	return replacer.Replace(s)
}

func matchCondition(w http.ResponseWriter, r *http.Request, objectETag string) bool {
	if etag := r.Header.Get("If-Match"); etag != "" && strings.Trim(etag, `"`) != objectETag {
		writePreconditionFailed(w)
		return false
	}
	return true
}
func writePreconditionFailed(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusPreconditionFailed)
	_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code></Error>`)
}
