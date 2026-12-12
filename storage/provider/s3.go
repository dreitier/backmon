package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go/logging"

	log "github.com/sirupsen/logrus"

	cfg "github.com/dreitier/backmon/config"
	fs "github.com/dreitier/backmon/storage/fs"
	dotstat "github.com/dreitier/backmon/storage/fs/dotstat"
)

type S3Client struct {
	Name          string
	AccessKey     string
	SecretKey     string
	AssumeRoleArn string
	Token         string
	Region        string
	Endpoint      string
	TLSSkipVerify bool
	// TLSCAFile is the path to a PEM file with additional CA certificates to trust for the endpoint
	TLSCAFile string
	// Proxy is the URL of an HTTP proxy for all requests of this client; empty means the proxy of the process environment
	Proxy             string
	ForcePathStyle    bool
	EnvName           string
	s3Client          *s3.Client
	AutoDiscoverDisks bool
	Disks             *cfg.DisksConfiguration

	// guards the lazy creation of s3Client: disk updates and API requests (e.g. downloads) run concurrently
	clientMu sync.Mutex
}

func getClient(c *S3Client) (*s3.Client, error) {
	c.clientMu.Lock()
	defer c.clientMu.Unlock()

	if c.s3Client != nil {
		return c.s3Client, nil
	}

	if c.Region == "" {
		log.Error("Region not set")
		return nil, errors.New("region not set")
	}

	httpClient, err := c.httpClient()

	if err != nil {
		return nil, err
	}

	loadOptions := []func(*config.LoadOptions) error{config.WithRegion(c.Region)}

	if httpClient != nil {
		// also applies to the STS requests made while resolving credentials
		loadOptions = append(loadOptions, config.WithHTTPClient(httpClient))
	}

	var awscfg = aws.Config{}

	if len(c.AccessKey) == 0 || len(c.SecretKey) == 0 {
		log.Debug("No access key or secret key provided, trying to use AWS credentials.")

		ctx := context.TODO()
		autoConf, err := config.LoadDefaultConfig(ctx, loadOptions...)

		if err != nil {
			log.Errorf("unable to load SDK config, %v", err)
			return nil, err
		}

		stsClient := sts.NewFromConfig(autoConf)
		callerIdentity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})

		if err != nil {
			log.Errorf("failed to get caller identity: %v", err)
			return nil, err
		}

		log.Debugf("Using Role ARN: %s", aws.ToString(callerIdentity.Arn))

		awscfg = autoConf

	} else {
		awscfg.Credentials = credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, c.Token)
		awscfg.Region = c.Region

		// set here already, so that the STS requests of assume_role_arn below use it as well
		if httpClient != nil {
			awscfg.HTTPClient = httpClient
		}
	}

	if len(c.AssumeRoleArn) > 0 {
		log.Infof("Trying to assume role %s", c.AssumeRoleArn)

		stsClient := sts.NewFromConfig(awscfg)
		assumeRoleOptions := append(loadOptions, config.WithCredentialsProvider(aws.NewCredentialsCache(
			stscreds.NewAssumeRoleProvider(
				stsClient,
				c.AssumeRoleArn,
				func(options *stscreds.AssumeRoleOptions) {
					hostname, err := os.Hostname()

					if err != nil {
						log.Debugf("Unable to get hostname %v", err)
						hostname = "unknown"
					}

					log.Infof("Setting RoleSessionName to '%s'", hostname)
					options.RoleSessionName = hostname
				},
			)),
		))
		assumeRoleCfg, err := config.LoadDefaultConfig(context.TODO(), assumeRoleOptions...)

		if err != nil {
			log.Errorf("Failed to assume role: %v", err)
			return nil, err
		}

		awscfg = assumeRoleCfg
	}

	if httpClient != nil {
		awscfg.HTTPClient = httpClient
	}

	logger := logging.LoggerFunc(func(classification logging.Classification, format string, v ...interface{}) {
		// your custom logging
		log.WithField("process", "s3").Debug(v...)
	})

	awscfg.Logger = logger
	// do NOT use aws.LogResponseWithBody:
	// when passing-through an S3 object (retrieving an object from AWS via GetObject and streaming to the client), it would fill-up the whole memory.
	awscfg.ClientLogMode = aws.LogRequestWithBody

	c.s3Client = s3.NewFromConfig(awscfg, func(o *s3.Options) {
		o.UsePathStyle = c.ForcePathStyle
		o.Region = c.Region

		if len(c.Endpoint) > 0 {
			log.Debugf("Setting Endpoint to: %s", c.Endpoint)
			o.BaseEndpoint = aws.String(c.Endpoint)
		}
	})

	return c.s3Client, nil
}

// httpClient returns a customized HTTP client, or nil if the default client of the SDK is sufficient
func (c *S3Client) httpClient() (aws.HTTPClient, error) {
	if !c.TLSSkipVerify && c.TLSCAFile == "" && c.Proxy == "" {
		return nil, nil
	}

	var rootCAs *x509.CertPool

	if c.TLSCAFile != "" {
		var err error
		rootCAs, err = cfg.LoadCertPool(c.TLSCAFile)

		if err != nil {
			return nil, fmt.Errorf("invalid tls_ca_file for environment %#q: %w", c.EnvName, err)
		}
	}

	if c.TLSSkipVerify {
		log.Warnf("TLS certificate verification is disabled for environment %#q (tls_skip_verify); consider tls_ca_file instead", c.EnvName)
	}

	var proxyURL *url.URL

	if c.Proxy != "" {
		var err error
		proxyURL, err = url.Parse(c.Proxy)

		if err != nil || proxyURL.Host == "" {
			return nil, fmt.Errorf("invalid proxy URL for environment %#q", c.EnvName)
		}

		log.Debugf("Using proxy %s for environment %#q", proxyURL.Redacted(), c.EnvName)
	}

	return awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		if proxyURL != nil {
			tr.Proxy = http.ProxyURL(proxyURL)
		}

		if (rootCAs != nil || c.TLSSkipVerify) && tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}

		if rootCAs != nil {
			tr.TLSClientConfig.RootCAs = rootCAs
		}

		if c.TLSSkipVerify {
			// explicit opt-in via `tls_skip_verify`, e.g. for MinIO with self-signed certificates
			tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // G402: explicit opt-in via `tls_skip_verify`
		}
	}), nil
}

// GetFileNames TODO: do something smart with unused parameter maxDepth
func (c *S3Client) GetFileNames(diskName string, maxDepth uint64) (*fs.DirectoryInfo, error) {
	client, err := getClient(c)

	if err != nil {
		return nil, fmt.Errorf("could not acquire S3 client instance: %w", err)
	}

	var continuationToken *string

	bucketRoot := &fs.DirectoryInfo{
		Name:    diskName,
		SubDirs: make(map[string]*fs.DirectoryInfo),
	}

	dotStatFiles := make(map[string] /* path to regular file*/ string /* path to .stat file */)

	for {
		// get items from the diskName
		result, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: &diskName, ContinuationToken: continuationToken})

		if err != nil {
			return nil, fmt.Errorf("failed to get objects in disk %#q: %w", diskName, err)
		}

		log.Infof("Retrieved %d items from disk %#q", len(result.Contents), diskName)

		c.appendFilesTo(&diskName, bucketRoot, result.Contents, &dotStatFiles)

		if !aws.ToBool(result.IsTruncated) {
			break
		}

		continuationToken = result.NextContinuationToken
	}

	dotstat.ApplyDotStatValuesRecursively(dotStatFiles, bucketRoot)
	c.cleanupTemporaryFiles(&dotStatFiles)

	return bucketRoot, nil
}

// Clean up files which have been temporarily downloaded for .stat introspection
func (c *S3Client) cleanupTemporaryFiles(dotStatFiles *map[string] /* path to regular file*/ string /* path to .stat file */) {
	for _, pathToDotStatFile := range *dotStatFiles {
		log.Debugf("Removing temporary file %s", pathToDotStatFile)
		err := os.Remove(pathToDotStatFile)

		if err != nil {
			log.Errorf("Unable to remove temporary file %s: %s", pathToDotStatFile, err)
		}
	}
}

func (c *S3Client) appendFilesTo(diskName *string, root *fs.DirectoryInfo, objects []types.Object, dotStatFiles *map[string] /* path to regular file*/ string /* path to .stat file */) {
	for _, obj := range objects {
		pathSegments := strings.Split(*obj.Key, "/")
		fileName := pathSegments[len(pathSegments)-1]
		pathSegments = pathSegments[0 : len(pathSegments)-1]
		currentDir := root

		for i := 0; i < len(pathSegments); i++ {
			next := currentDir.SubDirs[pathSegments[i]]

			if next == nil {
				next = &fs.DirectoryInfo{
					Name:    pathSegments[i],
					SubDirs: make(map[string]*fs.DirectoryInfo),
				}

				currentDir.SubDirs[pathSegments[i]] = next
			}

			currentDir = next
		}

		parentPath := strings.Join(pathSegments, "/")

		// if object is a .stat file, it is downloaded for later introspection
		if dotstat.IsStatFile(fileName) {
			// the key must match `Parent + "/" + Name` of the regular file, see dotstat.ApplyDotStatValues
			s3PathToNonStatFile := dotstat.RemoveDotStatSuffix(parentPath + "/" + fileName)

			localAbsolutePath, err := c.downloadToTempFile(diskName, obj.Key, parentPath)

			if err != nil {
				log.Errorf("Unable to download .stat file %s: %s", *obj.Key, err)
				continue
			}

			// .stat files are registered for later examination
			log.Debugf("Downloaded .stat file %s for %s to local path %s", *obj.Key, s3PathToNonStatFile, localAbsolutePath)
			(*dotStatFiles)[s3PathToNonStatFile] = localAbsolutePath

			continue
		}

		file := &fs.FileInfo{
			Name:       fileName,
			Parent:     parentPath,
			BornAt:     *obj.LastModified,
			ModifiedAt: *obj.LastModified,
			ArchivedAt: *obj.LastModified,
			Size:       *obj.Size,
		}

		currentDir.Files = append(currentDir.Files, file)
	}
}

// downloadToTempFile downloads the given object into a temporary file and returns the file's path
func (c *S3Client) downloadToTempFile(diskName *string, key *string, parentPath string) (string, error) {
	out, err := c.get(diskName, key)

	if err != nil {
		return "", err
	}

	defer func() {
		_ = out.Body.Close()
	}()

	tempFile, err := os.CreateTemp(os.TempDir(), "backmon_"+strings.ReplaceAll(strings.ReplaceAll(parentPath, "/", "_"), "\\", "_"))

	if err != nil {
		return "", fmt.Errorf("unable to create temporary file: %w", err)
	}

	_, err = io.Copy(tempFile, out.Body)
	closeErr := tempFile.Close()

	if err == nil {
		err = closeErr
	}

	if err != nil {
		_ = os.Remove(tempFile.Name())
		return "", fmt.Errorf("unable to write temporary file: %w", err)
	}

	return tempFile.Name(), nil
}

// objectKey returns the S3 key of a file; files in the bucket root have an empty parent
func objectKey(file *fs.FileInfo) string {
	if file.Parent == "" {
		return file.Name
	}

	return strings.TrimSuffix(file.Parent, "/") + "/" + file.Name
}

func (c *S3Client) get(diskName *string, fileName *string) (file *s3.GetObjectOutput, err error) {
	client, err := getClient(c)

	if err != nil {
		return nil, fmt.Errorf("could not acquire S3 client instance: %w", err)
	}
	getObjectInput := s3.GetObjectInput{Bucket: diskName, Key: fileName}
	out, err := client.GetObject(context.Background(), &getObjectInput)

	if err != nil {
		return nil, err
	}

	return out, nil
}

func (c *S3Client) GetDiskNames() ([]string, error) {
	client, err := getClient(c)

	if err != nil {
		return nil, fmt.Errorf("could not acquire S3 client instance: %w", err)
	}

	if c.AutoDiscoverDisks {
		return c.findAvailableDisksByAutoDiscovery(client)
	}

	return c.findAvailableDisksByInclusion(client)
}

// Find available disks by iterating over each available bucket. That assumes that the AWS user has the IAM permission `ListAllMyBuckets`
// @see #9
func (c *S3Client) findAvailableDisksByAutoDiscovery(client *s3.Client) ([]string, error) {
	var r []string

	log.Info("Auto-discovering disks based upon available S3 buckets...")
	result, err := client.ListBuckets(context.Background(), &s3.ListBucketsInput{})

	if err != nil {
		return nil, fmt.Errorf("failed to list S3 disks by auto discovery: %w", err)
	}

	for _, bucketAsDisk := range result.Buckets {
		log.Infof("Discovered bucket %s", *bucketAsDisk.Name)
		if c.hasAccessToBucket(client, bucketAsDisk.Name) {
			r = append(r, *bucketAsDisk.Name)
		} else {
			log.Warnf("Don't have access to bucket %s, discarding", *bucketAsDisk.Name)
		}
	}

	return r, nil
}

// Find available disks by iterating over disks.include configuration parameter
func (c *S3Client) findAvailableDisksByInclusion(client *s3.Client) ([]string, error) {
	var r []string

	log.Info("Finding disks based upon disks.include configuration parameter...")

	for keyAsBucketName := range c.Disks.GetIncludedDisks() {
		if c.hasAccessToBucket(client, &keyAsBucketName) {
			r = append(r, keyAsBucketName)
		}
	}

	return r, nil
}

// Check if objects from the bucket can be retrieved. It is basically a test for the IAM permission for GetObject
func (c *S3Client) hasAccessToBucket(client *s3.Client, bucketName *string) bool {
	// don't try to list items in ignored disks
	if !c.Disks.IsDiskIncluded(*bucketName) {
		return false
	}

	_, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(*bucketName)})

	if err != nil {
		log.Debugf("Unable to list items in S3 bucket %q, %v; won't use it as disk", *bucketName, err)
		return false
	}

	return true
}

func (c *S3Client) Download(disk string, file *fs.FileInfo) (bytes io.ReadCloser, length int64, contentType string, err error) {
	fullName := objectKey(file)

	out, err := c.get(&disk, &fullName)

	if err != nil {
		return nil, -1, "", fmt.Errorf("failed to download object %s from disk %s: %w", fullName, disk, err)
	}

	length = *out.ContentLength
	contentType = aws.ToString(out.ContentType)

	return out.Body, length, contentType, nil
}

func (c *S3Client) Delete(disk string, file *fs.FileInfo) error {
	//TODO: check out the s3 delete object documentation to make this work with versioned files
	client, err := getClient(c)

	if err != nil {
		return fmt.Errorf("could not acquire S3 client instance: %w", err)
	}
	fullName := objectKey(file)
	delObjectInput := s3.DeleteObjectInput{Bucket: &disk, Key: &fullName}
	out, err := client.DeleteObject(context.Background(), &delObjectInput)
	_ = fmt.Sprint(out)

	if err != nil {
		return fmt.Errorf("failed to delete object %s from disk %s: %w", fullName, disk, err)
	}

	return nil
}
