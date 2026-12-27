# The Atlas setup testkit's tests check, shaped like a site's.

variable "url" {
  type = string
}

env "test" {
  url = var.url
  migration {
    dir              = "file://migrations"
    revisions_schema = "public"
  }
}
