variable "VERSION" {
  default = "dev"
}

variable "COMMIT" {
  default = "unknown"
}

variable "BUILT_AT" {
  default = "unknown"
}

variable "IMAGE" {
  default = "kiln:local"
}

variable "CORE_IMAGE" {
  default = "kiln:core-local"
}

variable "LITE_IMAGE" {
  default = "kiln:lite-local"
}

variable "PLATFORM" {
  default = ""
}

variable "CACHE_FROM_CORE" {
  default = ""
}

variable "CACHE_TO_CORE" {
  default = ""
}

variable "CACHE_FROM_FULL" {
  default = ""
}

variable "CACHE_TO_FULL" {
  default = ""
}

variable "CACHE_FROM_LITE" {
  default = ""
}

variable "CACHE_TO_LITE" {
  default = ""
}

group "default" {
  targets = ["core", "full", "lite"]
}

group "ci-amd64" {
  targets = ["core", "full", "lite"]
}

group "ci-arm64" {
  targets = ["core-cacheonly", "full-cacheonly", "lite"]
}

target "_common" {
  context    = "."
  dockerfile = "deploy/docker/Dockerfile"
  platforms  = PLATFORM != "" ? [PLATFORM] : []
  args = {
    VERSION  = VERSION
    COMMIT   = COMMIT
    BUILT_AT = BUILT_AT
  }
}

target "core" {
  inherits   = ["_common"]
  target     = "core"
  tags       = [CORE_IMAGE]
  output     = ["type=docker"]
  cache-from = CACHE_FROM_CORE != "" ? [CACHE_FROM_CORE] : []
  cache-to   = CACHE_TO_CORE != "" ? [CACHE_TO_CORE] : []
}

target "core-cacheonly" {
  inherits   = ["_common"]
  target     = "core"
  output     = ["type=cacheonly"]
  cache-from = CACHE_FROM_CORE != "" ? [CACHE_FROM_CORE] : []
  cache-to   = CACHE_TO_CORE != "" ? [CACHE_TO_CORE] : []
}

target "full" {
  inherits   = ["_common"]
  target     = "full"
  tags       = [IMAGE]
  output     = ["type=docker"]
  cache-from = CACHE_FROM_FULL != "" ? [CACHE_FROM_FULL] : []
  cache-to   = CACHE_TO_FULL != "" ? [CACHE_TO_FULL] : []
}

target "full-cacheonly" {
  inherits   = ["_common"]
  target     = "full"
  output     = ["type=cacheonly"]
  cache-from = CACHE_FROM_FULL != "" ? [CACHE_FROM_FULL] : []
  cache-to   = CACHE_TO_FULL != "" ? [CACHE_TO_FULL] : []
}

target "lite" {
  inherits   = ["_common"]
  target     = "lite"
  tags       = [LITE_IMAGE]
  output     = ["type=docker"]
  cache-from = CACHE_FROM_LITE != "" ? [CACHE_FROM_LITE] : []
  cache-to   = CACHE_TO_LITE != "" ? [CACHE_TO_LITE] : []
}
