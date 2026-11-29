package vulndb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const registryManifestMediaTypes = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

type HTTPRegistryPuller struct {
	Client *http.Client
}

type registryReference struct {
	host, repository, reference string
}

type registryManifest struct {
	Layers []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	} `json:"layers"`
}

type registryToken struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
}

// PullLayer downloads one OCI distribution layer by media type using anonymous bearer access.
func (p HTTPRegistryPuller) PullLayer(ctx context.Context, source, mediaType string) (io.ReadCloser, error) {
	ref, err := parseRegistryReference(source)
	if err != nil {
		return nil, err
	}
	client := p.Client
	if client == nil {
		client = &http.Client{}
	}
	registryBase := "https://" + ref.host
	token, challenge, err := fetchRegistryToken(ctx, client, registryBase, ref)
	if err != nil {
		return nil, err
	}
	manifestURL := registryBase + "/v2/" + ref.repository + "/manifests/" + url.PathEscape(ref.reference)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", registryManifestMediaTypes)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("request OCI manifest: %w", err)
	}
	if response.StatusCode == http.StatusUnauthorized && challenge != nil {
		_ = response.Body.Close()
		token, err = fetchChallengeToken(ctx, client, *challenge)
		if err != nil {
			return nil, err
		}
		request, _ = http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		request.Header.Set("Accept", registryManifestMediaTypes)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err = client.Do(request)
		if err != nil {
			return nil, fmt.Errorf("request OCI manifest: %w", err)
		}
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("OCI registry returned HTTP %d for manifest", response.StatusCode)
	}
	var manifest registryManifest
	decodeErr := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&manifest)
	closeErr := response.Body.Close()
	if decodeErr != nil {
		return nil, fmt.Errorf("decode OCI manifest: %w", decodeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	digest := ""
	for _, layer := range manifest.Layers {
		if layer.MediaType == mediaType {
			digest = layer.Digest
			break
		}
	}
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		return nil, errors.New("OCI manifest does not contain the requested layer")
	}
	blobURL := registryBase + "/v2/" + ref.repository + "/blobs/" + url.PathEscape(digest)
	blobRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
	if err != nil {
		return nil, err
	}
	blobRequest.Header.Set("Authorization", "Bearer "+token)
	blobResponse, err := client.Do(blobRequest)
	if err != nil {
		return nil, fmt.Errorf("request OCI layer: %w", err)
	}
	if blobResponse.StatusCode != http.StatusOK {
		_ = blobResponse.Body.Close()
		return nil, fmt.Errorf("OCI registry returned HTTP %d for layer", blobResponse.StatusCode)
	}
	return blobResponse.Body, nil
}

func parseRegistryReference(value string) (registryReference, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.Contains(value, "://") || strings.ContainsAny(value, "?#@") {
		return registryReference{}, errors.New("invalid OCI image reference")
	}
	parts := strings.SplitN(value, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.Contains(parts[0], "\\") || strings.Contains(parts[1], "\\") {
		return registryReference{}, errors.New("OCI image reference must include a registry host and repository")
	}
	host := strings.ToLower(parts[0])
	repository := parts[1]
	if strings.ContainsAny(host, " :") || strings.Contains(repository, "..") {
		return registryReference{}, errors.New("invalid OCI image reference host or repository")
	}
	reference := "latest"
	if colon := strings.LastIndex(repository, ":"); colon >= 0 {
		reference = repository[colon+1:]
		repository = repository[:colon]
	}
	if repository == "" || reference == "" || strings.HasPrefix(repository, "/") {
		return registryReference{}, errors.New("invalid OCI image reference repository or tag")
	}
	return registryReference{host: host, repository: repository, reference: reference}, nil
}

type bearerChallenge struct {
	realm   string
	service string
	scope   string
}

func fetchRegistryToken(ctx context.Context, client *http.Client, base string, ref registryReference) (string, *bearerChallenge, error) {
	challenge := bearerChallenge{realm: base + "/token", service: ref.host, scope: "repository:" + ref.repository + ":pull"}
	token, err := fetchChallengeToken(ctx, client, challenge)
	if err == nil {
		return token, &challenge, nil
	}
	return "", &challenge, err
}

func fetchChallengeToken(ctx context.Context, client *http.Client, challenge bearerChallenge) (string, error) {
	parsed, err := url.Parse(challenge.realm)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("OCI token realm must use HTTPS")
	}
	query := parsed.Query()
	if challenge.service != "" {
		query.Set("service", challenge.service)
	}
	query.Set("scope", challenge.scope)
	parsed.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("request OCI bearer token: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OCI token service returned HTTP %d", response.StatusCode)
	}
	var result registryToken
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return "", fmt.Errorf("decode OCI bearer token: %w", err)
	}
	if result.Token == "" {
		result.Token = result.AccessToken
	}
	if result.Token == "" {
		return "", errors.New("OCI token response did not include a token")
	}
	return result.Token, nil
}
