# cephdecl RPM spec.
#
# The Version and Release lines below carry buildable defaults so this spec works on its
# own, but the Makefile (`make srpm` / `make rpm`) renders them to the derived RPM_VERSION
# and RPM_RELEASE before calling rpmbuild. Pre-release tags such as v0.2.0-rc1 are
# normalized to RPM tilde form (0.2.0~rc1) by the Makefile.

Name:           cephdecl
Version:        0.1.0
Release:        1%{?dist}
Summary:        Declarative Day-0 to Day-2 Ceph deployment CLI

# FIXME: no LICENSE file in the repo yet — Apache-2.0 is a placeholder; confirm and add a LICENSE.
License:        Apache-2.0
URL:            https://github.com/nizamial09/ceph-declarative
Source0:        %{name}-%{version}.tar.gz

# Pure-Go + cgo(librados) binary; restrict to the arches go-ceph/librados support.
ExclusiveArch:  x86_64 aarch64 ppc64le s390x

# gcc + librados-devel are needed for the cgo rados binding.
BuildRequires:  gcc
BuildRequires:  golang >= 1.26
BuildRequires:  librados-devel
BuildRequires:  systemd-rpm-macros

# cephadm is deliberately NOT an RPM dependency. It is tied to a specific Ceph release, and
# cephdecl is version-agnostic: it only shells out to whatever `cephadm` the operator has
# installed for the Ceph version they chose to deploy. Pinning it here would couple cephdecl to
# one packaged cephadm/Ceph version. Operators install the matching cephadm themselves.
# The librados.so.2()(64bit) runtime dependency (the cgo-linked client library) IS still
# auto-detected from the ELF binary by rpmbuild's dependency generator.

%description
cephdecl is a standalone Go CLI for declarative Day-0 to Day-2 Ceph deployment. It parses
YAML manifests, idempotently bootstraps a cluster with cephadm, pushes batched orchestrator
specs over native RADOS, and blocks at a readiness gate until the cluster converges.

%prep
%autosetup -n %{name}-%{version}

%build
export CGO_ENABLED=1
export CGO_CFLAGS="%{build_cflags}"
export CGO_LDFLAGS="%{build_ldflags}"
# Build strictly offline from the vendored tree: no module or toolchain downloads.
export GOFLAGS="-mod=vendor"
export GOPROXY=off
export GOTOOLCHAIN=local
go build -mod=vendor -buildmode=pie -trimpath \
    -ldflags "-X main.version=%{version} -X main.commit=unknown -X main.buildDate=unknown -compressdwarf=false" \
    -o %{name} ./cmd/%{name}

%install
install -D -m 0755 %{name} %{buildroot}%{_bindir}/%{name}
install -D -m 0644 packaging/%{name}.tmpfiles %{buildroot}%{_tmpfilesdir}/%{name}.conf

%post
# Create /var/lib/cephdecl from tmpfiles (no mkdir hacks: stays RHEL Image Mode / bootc clean).
%tmpfiles_create_package %{name} %{_tmpfilesdir}/%{name}.conf

%files
%doc README.md
%{_bindir}/%{name}
%{_tmpfilesdir}/%{name}.conf
# NOTE: no %license entry — the repo has no LICENSE file yet. Add `%license LICENSE` here
# once it exists.

%changelog
* Sat Dec 12 2026 cephdecl maintainers <noreply@example.com> - 0.1.0-1
- Initial RPM packaging.
