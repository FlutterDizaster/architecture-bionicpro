package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

// Отчёты лежат в S3 по ключу <hmac(username)>/<processed_until>/<from>_<to>.json.
// processed_until в ключе работает как версия: после нового прогона ETL у отчёта новый адрес,
// поэтому старую копию в кеше CDN сбрасывать не нужно. HMAC вместо username: адрес не угадать
// и логин не светится в ссылке.
type reportStore struct {
	s3      *minio.Client
	bucket  string
	secret  []byte
	cdn     string
	linkKey string
}

// Ссылка на CDN живёт недолго: отчёт с медицинскими данными, переслать её можно, но через 5 минут она умрёт
const linkTTL = 5 * time.Minute

func newReportStore() *reportStore {
	c, err := minio.New(env("S3_ENDPOINT", "s3:8333"), &minio.Options{
		Creds: credentials.NewStaticV4(env("S3_ACCESS_KEY", "reports-api"), env("S3_SECRET_KEY", ""), ""),
	})
	if err != nil {
		log.Fatal(err)
	}
	st := &reportStore{
		s3:      c,
		bucket:  env("S3_BUCKET", "reports"),
		secret:  []byte(env("REPORT_KEY_SECRET", "")),
		cdn:     env("CDN_URL", "http://localhost:8090"),
		linkKey: env("CDN_LINK_SECRET", ""),
	}
	if len(st.secret) == 0 || st.linkKey == "" {
		log.Fatal("REPORT_KEY_SECRET и CDN_LINK_SECRET должны быть заданы")
	}
	go st.ensureBucket()
	return st
}

// S3 стартует дольше нас, поэтому бакет создаём в фоне с повторами
func (st *reportStore) ensureBucket() {
	ctx := context.Background()
	for {
		ok, err := st.s3.BucketExists(ctx, st.bucket)
		if err == nil && !ok {
			err = st.s3.MakeBucket(ctx, st.bucket, minio.MakeBucketOptions{})
		}
		if err == nil {
			break
		}
		log.Println("s3: бакет ещё недоступен:", err)
		time.Sleep(3 * time.Second)
	}
	// старые версии отчётов никому не нужны: через 30 дней S3 удаляет их сам
	lc := lifecycle.NewConfiguration()
	lc.Rules = []lifecycle.Rule{{ID: "expire-old-reports", Status: "Enabled",
		Expiration: lifecycle.Expiration{Days: 30}}}
	if err := st.s3.SetBucketLifecycle(ctx, st.bucket, lc); err != nil {
		log.Println("s3: lifecycle не применился:", err)
	}
}

func (st *reportStore) key(rep report) string {
	m := hmac.New(sha256.New, st.secret)
	m.Write([]byte(rep.Username))
	return hex.EncodeToString(m.Sum(nil))[:32] + "/" + rep.ProcessedUntil + "/" + rep.From + "_" + rep.To + ".json"
}

func (st *reportStore) exists(ctx context.Context, key string) (bool, error) {
	_, err := st.s3.StatObject(ctx, st.bucket, key, minio.StatObjectOptions{})
	if err == nil {
		return true, nil
	}
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return false, nil
	}
	return false, err
}

func (st *reportStore) put(ctx context.Context, key string, rep report) error {
	body, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	_, err = st.s3.PutObject(ctx, st.bucket, key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{
		ContentType:        "application/json",
		ContentDisposition: `attachment; filename="bionicpro-report-` + rep.From + "_" + rep.To + `.json"`,
	})
	return err
}

// Подпись в формате nginx secure_link: base64url(md5(expires + uri + " " + secret))
func (st *reportStore) cdnURL(key string) string {
	uri := "/" + st.bucket + "/" + key
	expires := strconv.FormatInt(time.Now().Add(linkTTL).Unix(), 10)
	sum := md5.Sum([]byte(expires + uri + " " + st.linkKey))
	sig := base64.RawURLEncoding.EncodeToString(sum[:])
	return st.cdn + uri + "?md5=" + sig + "&expires=" + expires
}
