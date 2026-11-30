group "default" {
  targets = ["php-nginx"]
}

target "php-nginx" {
  context    = "."
  dockerfile = "images/php-nginx/Dockerfile"
  target     = "runtime"
  tags       = ["magelift/php-nginx:local"]
}

target "php-builder" {
  inherits = ["php-nginx"]
  target   = "builder"
  tags     = ["magelift/php-builder:local"]
}

target "php-nginx-supported" {
  inherits = ["php-nginx"]
  platforms = ["linux/amd64", "linux/arm64"]
  attest = [
    "type=sbom",
    "type=provenance,mode=max,version=v1",
  ]
  matrix = {
    php = [
      { branch = "8.3", base = "docker.io/library/php:8.3.37-fpm-trixie@sha256:f4156d29d5d5926242b563ae311a493b2718154d3030335564a3078638a9793c" },
      { branch = "8.4", base = "docker.io/library/php:8.4.28-fpm-trixie@sha256:89598ce2b089ebe8dd3772f7188a2d47300145fbcea6578de2db96c8e8f026bb" },
      { branch = "8.5", base = "docker.io/library/php:8.5.13-fpm-trixie@sha256:d553ecd923f2c205b416b0823015d9dc1553ac6f45cc9eda534eccb5fa7fd1d9" },
    ]
  }
  name = "php-nginx-${replace(php.branch, ".", "-")}"
  args = {
    PHP_BASE = php.base
    PHP_BRANCH = php.branch
  }
  tags = ["magelift/php-nginx:${php.branch}-local"]
}

target "php-builder-supported" {
  inherits = ["php-nginx"]
  platforms = ["linux/amd64", "linux/arm64"]
  attest = [
    "type=sbom",
    "type=provenance,mode=max,version=v1",
  ]
  matrix = {
    php = [
      { branch = "8.3", base = "docker.io/library/php:8.3.37-fpm-trixie@sha256:f4156d29d5d5926242b563ae311a493b2718154d3030335564a3078638a9793c" },
      { branch = "8.4", base = "docker.io/library/php:8.4.28-fpm-trixie@sha256:89598ce2b089ebe8dd3772f7188a2d47300145fbcea6578de2db96c8e8f026bb" },
      { branch = "8.5", base = "docker.io/library/php:8.5.13-fpm-trixie@sha256:d553ecd923f2c205b416b0823015d9dc1553ac6f45cc9eda534eccb5fa7fd1d9" },
    ]
  }
  target   = "builder"
  args = {
    PHP_BASE = php.base
    PHP_BRANCH = php.branch
  }
  name     = "php-builder-${replace(php.branch, ".", "-")}"
  tags     = ["magelift/php-builder:${php.branch}-local"]
}
