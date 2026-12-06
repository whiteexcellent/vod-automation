"""A separate, paused sample installation never opens the production queue."""

import json
from pathlib import Path

from .config import DEFAULTS, ROOT, validate, validate_profile
from .errors import Blocked


def sample_only(cfg):
    return cfg.get("execution_profile", "production") == "sample"


def require_production(cfg):
    if sample_only(cfg):
        raise Blocked("Küçük deneme profilinde tam yayın kuyruğu, keşif ve YouTube yüklemesi kapalıdır")


def require_sample(cfg):
    if not sample_only(cfg):
        raise Blocked("Küçük deneme için START_SAMPLE_PANEL.bat ile ayrı deneme profilini açın; ana kuyruğu devam ettirmeyin")
    validate_profile(cfg)


def ensure_database_profile(cfg, db):
    """Bind a new empty sample store; refuse accidental production DB reuse.

    The role is checked at start and at each resume/sample entry point. It is
    not a replacement for OS file permissions against a hostile local writer.
    """
    key = "execution.profile"
    if Path(db.root).resolve() != Path(cfg["data_dir"]).resolve():
        raise Blocked("Veritabanının konumu profilin veri alanıyla eşleşmiyor")
    expected = {"role": "sample", "data_dir": str(Path(cfg["data_dir"]).resolve()),
                "production_data_dir": str(Path(cfg.get("production_data_dir") or cfg["data_dir"]).resolve())}
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        row = connection.execute("SELECT value FROM settings WHERE key=?", (key,)).fetchone()
        try:
            role = json.loads(row["value"]) if row else None
        except (ValueError, TypeError):
            raise Blocked("Veri alanının profil kaydı geçersiz; otomasyon açılmadı") from None
        if row is not None and (not isinstance(role, dict) or role.get("role") != "sample"):
            raise Blocked("Veri alanının profil kaydı geçersiz; otomasyon açılmadı")
        if not sample_only(cfg):
            if role is not None:
                raise Blocked("Bu veri alanı küçük deneme profiline ayrılmış; ana yayın profiliyle açılamaz")
            return
        require_sample(cfg)
        if role is not None and role != expected:
            raise Blocked("Deneme veri alanı kayıtlı profil yollarıyla eşleşmiyor")
        for table in ("jobs", "uploads", "sources", "transfers", "streams", "events"):
            if connection.execute("SELECT 1 FROM " + table + " LIMIT 1").fetchone():
                raise Blocked("Bu veri alanında üretim kayıtları var; küçük deneme için boş ve ayrı bir alan gerekli")
        if role is None:
            if connection.execute("SELECT 1 FROM settings LIMIT 1").fetchone():
                raise Blocked("Bu veri alanının mevcut ayarları var; küçük deneme için boş ve ayrı bir alan gerekli")
            connection.execute("INSERT INTO settings VALUES(?,?)", (key, json.dumps(expected)))


def create_sample_config(cfg, output=None):
    require_production(cfg)
    production = Path(cfg["data_dir"]).resolve()
    data = production.with_name(production.name + "-samples")
    config_file = Path(cfg.get("_config_path") or ROOT / "config.json")
    destination = Path(output).resolve() if output else config_file.with_name("config.sample.json")
    if destination.is_symlink() or destination.exists():
        raise ValueError("Deneme yapılandırması zaten var; mevcut dosya değiştirilmedi")
    if not destination.parent.is_dir() or destination.parent.is_symlink():
        raise ValueError("Deneme yapılandırması için mevcut, normal bir klasör gerekli")
    if data.exists() or data.is_symlink():
        raise ValueError("Deneme veri klasörü zaten var; boş ve ayrı bir konum seçilmeden kurulum yapılmaz")
    sample = dict(DEFAULTS)
    sample.update(execution_profile="sample", production_data_dir=str(production), data_dir=str(data),
                  automation_paused=True, dry_run=True, port=8789 if cfg.get("port") == 8788 else 8788, minimum_free_gb=0.25,
                  channel_slug=cfg.get("channel_slug", ""), kick_channel_url=cfg.get("kick_channel_url", ""),
                  youtube_client_secrets=str(data / "unused-client.json"), youtube_token=str(data / "unused-token.json"))
    validate(sample)
    with destination.open("x", encoding="utf-8") as handle:
        json.dump(sample, handle, ensure_ascii=False, indent=2)
        handle.write("\n")
    return {"created": True, "config_path": str(destination), "data_dir": str(data),
            "production_data_dir": str(production), "port": sample["port"], "paused": True,
            "message": "Ayrı deneme profili oluşturuldu. Ana kuyruk ve internet durumu değiştirilmedi."}
