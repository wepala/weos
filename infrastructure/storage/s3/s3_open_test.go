package s3_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/services"
	weoss3 "github.com/wepala/weos/v3/infrastructure/storage/s3"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
)

// readingClient builds an S3 client whose GetObject is answered from objects,
// with NoSuchKey for a key it does not hold, or with fail for every call when
// fail is set. Every key asked for is recorded in gets.
func readingClient(objects map[string]string, fail error, gets *[]string) *s3sdk.Client {
	answer := middleware.InitializeMiddlewareFunc("fakeGetObject",
		func(_ context.Context, in middleware.InitializeInput, _ middleware.InitializeHandler) (
			middleware.InitializeOutput, middleware.Metadata, error,
		) {
			get, ok := in.Parameters.(*s3sdk.GetObjectInput)
			if !ok {
				return middleware.InitializeOutput{}, middleware.Metadata{}, errors.New("unexpected call")
			}
			key := aws.ToString(get.Key)
			*gets = append(*gets, key)
			if fail != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, fail
			}
			body, found := objects[key]
			if !found {
				return middleware.InitializeOutput{}, middleware.Metadata{}, &types.NoSuchKey{Message: aws.String("missing")}
			}
			return middleware.InitializeOutput{Result: &s3sdk.GetObjectOutput{
				Body:          io.NopCloser(strings.NewReader(body)),
				ContentLength: aws.Int64(int64(len(body))),
				LastModified:  aws.Time(time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)),
			}}, middleware.Metadata{}, nil
		})
	return s3sdk.New(s3sdk.Options{
		Region:      testRegion,
		Credentials: aws.AnonymousCredentials{},
		APIOptions: []func(*middleware.Stack) error{
			func(stack *middleware.Stack) error { return stack.Initialize.Add(answer, middleware.Before) },
		},
	})
}

const storedKey = "accounts/acct_1/uploads/fixed-id-123-acme-checking-2026-03.pdf"

func TestOpen_ReadsTheObjectBack(t *testing.T) {
	var gets []string
	client := readingClient(map[string]string{storedKey: "%PDF statement bytes"}, nil, &gets)
	svc := weoss3.New(client, testBucket, testRegion, nopLogger{})

	reader, ok := svc.(services.FileReader)
	if !ok {
		t.Fatal("the S3 backend cannot read a file back")
	}
	file, err := reader.Open(context.Background(), storedKey)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read the object: %v", err)
	}
	if string(body) != "%PDF statement bytes" {
		t.Errorf("body = %q, want %q", body, "%PDF statement bytes")
	}
	if file.Size != int64(len(body)) {
		t.Errorf("Size = %d, want %d", file.Size, len(body))
	}
	if want := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC); !file.ModTime.Equal(want) {
		t.Errorf("ModTime = %v, want %v", file.ModTime, want)
	}
}

func TestOpen_AMissingObjectIsErrFileNotFound(t *testing.T) {
	cases := map[string]error{
		"NoSuchKey":                    nil,
		"a bare NotFound from a store": &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found"},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			var gets []string
			svc := weoss3.New(readingClient(map[string]string{}, fail, &gets), testBucket, testRegion, nopLogger{})

			file, err := svc.(services.FileReader).Open(context.Background(), storedKey)
			if !errors.Is(err, services.ErrFileNotFound) {
				t.Fatalf("Open() error = %v, want services.ErrFileNotFound", err)
			}
			if file != nil {
				t.Error("Open() handed back a file for a missing object")
			}
		})
	}
}

func TestOpen_ABucketThatFailsIsNotAMissingFile(t *testing.T) {
	var gets []string
	fail := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	svc := weoss3.New(readingClient(nil, fail, &gets), testBucket, testRegion, nopLogger{})

	_, err := svc.(services.FileReader).Open(context.Background(), storedKey)
	if err == nil || errors.Is(err, services.ErrFileNotFound) {
		t.Fatalf("Open() error = %v, want a failure that is not ErrFileNotFound", err)
	}
	// The route logs this error. AccessDenied is also what S3 answers for a
	// missing key without s3:ListBucket, so it names both permissions; it is
	// never read as a missing file. Finding wm-g0sz4c.
	for _, want := range []string{"s3:GetObject", "s3:ListBucket", testBucket} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Open() error = %q, want it to name %s", err, want)
		}
	}
}

func TestOpen_AnotherFailureNamesNoPermission(t *testing.T) {
	var gets []string
	fail := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"}
	svc := weoss3.New(readingClient(nil, fail, &gets), testBucket, testRegion, nopLogger{})

	_, err := svc.(services.FileReader).Open(context.Background(), storedKey)
	if err == nil || errors.Is(err, services.ErrFileNotFound) {
		t.Fatalf("Open() error = %v, want a failure that is not ErrFileNotFound", err)
	}
	if strings.Contains(err.Error(), "s3:GetObject") {
		t.Errorf("Open() error = %q blames a permission for a failure that is not a denial", err)
	}
}

func TestOpen_RefusesAKeyThatIsNotAnUploadWithoutAskingTheBucket(t *testing.T) {
	var gets []string
	svc := weoss3.New(readingClient(map[string]string{"secrets/plaid.json": "tokens"}, nil, &gets),
		testBucket, testRegion, nopLogger{})

	for _, key := range []string{"secrets/plaid.json", "accounts/../secrets/x", "accounts/acct_1/uploads/../../b", ""} {
		_, err := svc.(services.FileReader).Open(context.Background(), key)
		if !errors.Is(err, services.ErrFileNotFound) {
			t.Errorf("Open(%q) error = %v, want services.ErrFileNotFound", key, err)
		}
	}
	if len(gets) != 0 {
		t.Errorf("the bucket was read for keys that are not uploads: %v", gets)
	}
}
