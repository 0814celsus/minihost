from app.projects.builder import GENERATED_DOCKERFILE, prepare, render_dockerfile


def test_r_with_renv_lock(tmp_path):
    (tmp_path / "renv.lock").write_text("{}")
    df = render_dockerfile("r", tmp_path)
    assert df.startswith("# Generated") and "FROM platform/r-base:latest" in df
    assert "renv::restore" in df and "pak::local_install_deps" not in df
    assert "pak::sysreqs_fix_installed()" in df
    assert df.rstrip().endswith("USER app")


def test_r_with_description(tmp_path):
    (tmp_path / "DESCRIPTION").write_text("Package: x\n")
    df = render_dockerfile("r", tmp_path)
    assert "pak::local_install_deps" in df and "renv" not in df


def test_r_without_dependency_files(tmp_path):
    df = render_dockerfile("r", tmp_path)
    assert "RUN" not in df and "COPY --chown=app:app . /app" in df


def test_python_variants(tmp_path):
    (tmp_path / "requirements.txt").write_text("pandas\n")
    assert "uv pip install" in render_dockerfile("python", tmp_path)
    (tmp_path / "pyproject.toml").write_text("[project]\nname='x'\nversion='0'\n")
    df = render_dockerfile("python", tmp_path)
    assert "uv sync --inexact" in df and "--frozen" not in df
    (tmp_path / "uv.lock").write_text("")
    assert "uv sync --frozen" in render_dockerfile("python", tmp_path)


def test_prepare_prefers_repo_dockerfile(tmp_path):
    (tmp_path / "Dockerfile").write_text("FROM scratch\n")
    assert prepare("python", tmp_path) == "Dockerfile"
    assert not (tmp_path / GENERATED_DOCKERFILE).exists()
    assert ".git" in (tmp_path / ".dockerignore").read_text()


def test_prepare_generates_dockerfile_and_keeps_dockerignore(tmp_path):
    (tmp_path / ".dockerignore").write_text("secret.csv\n")
    assert prepare("r", tmp_path) == GENERATED_DOCKERFILE
    assert (tmp_path / GENERATED_DOCKERFILE).is_file()
    assert (tmp_path / ".dockerignore").read_text() == "secret.csv\n"
