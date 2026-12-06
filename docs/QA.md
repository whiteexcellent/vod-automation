# Doğrulama kaydı — 0.6.0

Tarih: 6 Aralık 2026. Bu kayıt, kullanıcının internet ve disk sınırı altında **çevrimdışı geliştirme doğrulamasını** gösterir. Gerçek Kick VOD aktarımı veya YouTube hesabına yükleme yapılmış sayılmaz.

**Kapsam:** Aşağıdaki tablolar `41c6001` kaynak sürümünün yerel doğrulama kaydıdır. Daha sonraki commit'lerin Windows/Linux sonuçları [GitHub Actions](https://github.com/whiteexcellent/vod-automation/actions/workflows/offline.yml) ekranında, ilgili commit'e bağlı `offline-qa-*` raporlarında tutulur; atlanan testler ayrıca raporlanır. GitHub'ın ilk Windows koşumu kısa DOS yol adları ile tam yolların karşılaştırılmasında bir kaynak koruma hatasını ve test fixture varsayımlarını ortaya çıkardı. Kaynak koruması aynı fiziksel yolu tek biçimde karşılaştıracak şekilde düzeltildi; fixture'lar çözümlenmiş yolları kullanır. Windows Run komutunun 260 UTF-16 birim sınırı korunur.

**Son Windows ve Linux kontrolleri çıkış kodu 0 ile tamamlandı.** Windows komutu `.venv\Scripts\python.exe -u -X utf8 tools\verify.py --offline --browser`; Linux komutu `/usr/bin/python3 -X utf8 tools/verify.py --offline` idi. Son uygulama/test değişiklikleri bu kontrollerden önce yapıldı. Sonrasında rapor, kaynak paketleme ve Git işlemleri tamamlandı.

## Sonuçlar

| Kontrol | Windows | Linux |
| --- | --- | --- |
| Python test paketi | **509 test: 475 başarılı, 34 atlandı** | **509 test: 500 başarılı, 9 atlandı** |
| Başarısızlık / hata | **0 / 0** | **0 / 0** |
| Ana panel mantığı | **54 kontrol + 4 denetim grubu başarılı** | **54 kontrol + 4 denetim grubu başarılı** |
| Bakım paneli mantığı | **12 grup başarılı** | **12 grup başarılı** |
| Ana panel, gerçek Chrome | **59 senaryo grubu başarılı** | Çalıştırılmadı |
| Bakım paneli, gerçek Chrome | **8 ek tarayıcı grubu başarılı** | Çalıştırılmadı |
| Beklenmeyen dış ağ girişimi | **Python 0; iki tarayıcı paketi 0** | **Python 0** |

Bakım tarayıcı raporundaki 20 grup, aynı 12 mantık grubu ile 8 ek Chrome grubunun toplamıdır; 20 ayrı tarayıcı senaryosu diye sayılmaz. Atlamalar başarılı test sayısına eklenmedi. Windows ve Linux aynı paketi farklı ortamlarla çalıştırır; sayıları toplanıp iki katı kadar farklı test varmış gibi sunulmaz.

Ağ korumasının kendi testi her ortamda 6 beklenen engellemeyi doğruladı. Bunlar yasak ağ girişimi sayacındaki beklenmeyen girişimler değildir. Koruma Python soket/DNS işlemleri ve onaylı alt süreçler ile tarayıcı isteklerini kapsar; işletim sistemi güvenlik duvarı iddiası taşımaz.

## Ortam ve ham kanıt

Windows: Windows-11-10.0.26300-SP0, Python 3.12.10, önceden kurulu Chrome. Python kapısı 153.719 saniye; ana panel Chrome 29.500 saniye; bakım paneli Chrome 6.672 saniye sürdü.

Linux: Python 3.13.5. Python kapısı 21.241 saniye sürdü. Bu ortamda tarayıcı veya yeni paket kurulmadı.

- Son Windows raporu: [QA_REPORT.json](QA_REPORT.json).
- Son Linux raporu: [QA_REPORT-0.6.0-cloud.json](QA_REPORT-0.6.0-cloud.json).
- İlk Windows denemesi ve yakalanan hatalar: [QA_REPORT-0.6.0-windows-initial.json](QA_REPORT-0.6.0-windows-initial.json).
- Önceki başarılı 0.5.1 kaydı: [QA-0.5.1.md](QA-0.5.1.md), [QA_REPORT-0.5.1.json](QA_REPORT-0.5.1.json).

## İlk Windows kontrolü neden başarısızdı?

İlk Windows denemesinde 504 testte 10 başarısızlık ve 5 hata vardı. Bu sonuç saklandı ve başarılı gibi raporlanmadı. İki uygulama hatası ve test ortamına özgü bir kurulum koşulu ayrıştırıldı:

1. Windows'ta yol üzerinden alınan `ctime` oluşturulma zamanını, açık dosya üzerinden alınan `ctime` değişiklik zamanını gösterebiliyordu. Bu fark sağlam dosyaları `planned_file_changed` gerekçesiyle engelliyordu. Parmak izi Windows'ta ortak `st_birthtime_ns` ile normalleştirildi; kimlik, boyut, mtime, bağlantı sayısı ve SHA-256 korunuyor.
2. Yalnızca `FILE_READ_ATTRIBUTES` isteyen dizin tutamacı yeniden adlandırmayı engellemiyordu. `FILE_LIST_DIRECTORY` erişimi eklenerek silme paylaşımının reddedilmesi etkili hale getirildi. Geçici native deneyde izin verilen yeniden adlandırma artık paylaşım hatası aldı.
3. Windows hesabı symlink oluşturma yetkisine sahip değildi. Bu dört hazırlık hatası açık yetenek atlamalarına çevrildi. Hardlink ve kayıt klasörü korumaları bağımsız, çalışan testlere ayrıldı; gerçek Windows tutamaç testleri atlanmadı.

Düzeltmelerin ardından Windows'ta odaklı depolama paketi **42 testte 0 hata, 6 atlama**, örnek paketi **44 testte 0 hata, 9 atlama** verdi. Sonra yukarıdaki toplu kapı tekrar çalıştırıldı. Test paketi 0.5.1'deki 349'dan 509 teste çıktı.

## Karşı inceleme ve yeni kapsam

Ayrıntılı hata/etki/düzeltme listesi [AUDIT-0.6.0.md](AUDIT-0.6.0.md) içindedir. Başlıca doğrulamalar:

- Ayrı deneme profili üretim veritabanı, yan dosya veya yanlış rol üzerinden ana kuyruğu açamaz. Gerçek CLI/HTTP deneme devamı, geçici üretim veritabanındaki 19 işi ve duraklatmayı aynen korur.
- Örnek planı yereldir; duraklatılmışken çalıştırma engellenir. Her plan tek kullanımlıktır. Toplam gövde, başlık/çerçeve, süre, istek, çözünürlük ve çıktı sınırları uygulanır; büyük VOD'a geri dönüş yoktur.
- Değişen örnek klasörü/üst klasörü, hata kaydı ve temizliğin başka dosyalara ulaşmasına izin vermez. Kilit bağlantıları dış dosyaya ilk baytı yazamaz.
- Tamamlanmamış, doğrulanmamış, kaynak olarak kullanılan veya incelenmemiş Shorts içeren işler temizlenmez. Manuel ve otomatik planlar sürüme bağlıdır; dosya emekliliği, eşzamanlı kaynak ekleme ve yeniden deneme ile koordine edilir.
- Deneme işçisinin başlatma/kapanış yarışı, açık durdurma ve join ile ele alınır. Sample profili keşif, üretim, platform ve saklama işçilerini başlatmaz.
- Yönetici yetkisi, aynı kaynaktan yazma, ayar sürümü çakışması, kaybolan yanıt, eski oturum yanıtı, plan süresi ve açık onay kontrol edilir.
- Windows başlangıç planı, sahip olunan kayıt, gizli başlatma, dönen günlük ve sınırlı yeniden başlatma davranışı sahte kayıt/işlem arayüzleriyle sınanır. Gerçek HKCU kaydı kurulmaz.

## Görsel kontrol

Chrome çıktıları `C:\Users\zulak\Downloads\vod-automation\data\panel-qa-UjWRYP` ve `C:\Users\zulak\Downloads\vod-automation\data\maintenance-qa-S2MQkf` altındadır. Bakım panelinin örnek masaüstü ve üretim mobil görünümleri gözle incelendi: alanlar ve durum metinleri okunabilir, incelenen görüntülerde yatay taşma yok. Ekranlardaki aktif örnek, hazır dosyalar, sınama amaçlı HTML metni ve başlangıç bildirimleri sentetik tarayıcı verisidir. Gerçek kurulumun durumu aşağıdadır. Görüntüler kaynak ZIP'ine eklenmedi.

## Gerçek kurulumun son yerel durum okuması

| Alan | Durum |
| --- | --- |
| Proje | `C:\Users\zulak\Downloads\vod-automation` |
| Sürüm | **0.6.0** |
| Kick / YouTube | **jantoo / @imjanto** |
| Kuyruk | **19 `waiting_space` işi** |
| Genel kontrol | **`paused=true`, `revision=1`, `configuration_error=false`** |
| Yükleme modu | **`dry_run=true`** |
| Görünürlük / üretim kalitesi | **`private` / `preserve`** |
| Ana panel / deneme paneli | **8787 ve 8788 portları kapalı** |
| Otomatik temizlik | **Kapalı, politika sürümü 0** |
| Windows başlangıcı | **Yerel plan hazır; kayıt kurulmamış** |
| Küçük deneme | **Ayrı `config.sample.json` oluşturuldu, başlangıç duraklatılmış; servis/data klasörü oluşturulmadı** |
| YouTube bağlantısı | **İstemci/token, hedef kanal kimliği ve izleyici kitlesi seçimi eksik** |

Özel üretim yapılandırması, kimlik bilgileri ve medya kaynak yamalarıyla değiştirilmedi. Üretim medya temizliği, Kick metadata/arşiv/medya isteği, OAuth veya YouTube yüklemesi yapılmadı. Paket/model/tarayıcı indirilmedi. Pazartesi veya başka bir tarihte otomatik devam görevi oluşturulmadı.

## Kalan gerçek kullanım adımları

Yayıncının masaüstü OAuth kurulumu ve kanal hesabı bağlantısı, doğru YouTube kanal kimliği, izleyici kitlesi ve son başlık/kapak tercihi tamamlanmalıdır. Kullanıcı uygun olduğunda önce ayrı profilde 30–60 saniyelik, düşük çözünürlüklü gerçek örnek; daha sonra kontrollü gizli yükleme ve uzun süreli çalışma deneyi gerekir. Bunların sonuçları bu raporda doğrulanmış değildir.

Deneme HTTP gövde bütçesi ağ protokolü ek yükünü veya işletim sistemi tamponlarını kapsamaz. Dar HLS desteği her Kick VOD'una uyum garantisi vermez. Depolama temizliği son kaydedilmiş YouTube doğrulamasına dayanır; uzak değişiklikleri yeni sorgu olmadan bilemez. Kaynak dosyalar korunduğundan tam yayın aktarımı için yine yeterli disk alanı gerekir. YouTube'un yeniden işlediği görüntü için kayıpsızlık garantisi verilmez.

## Windows atlamaları

- `test_symbolic_link_outputs_are_rejected_when_supported (test_ai_integrity.ShortIntegrityTests.test_symbolic_link_outputs_are_rejected_when_supported)` — 'This Windows account cannot create symbolic links'
- `test_generated_cover_rejects_link_without_overwriting_target (test_audit_media.GeneratedCoverIsolationTests.test_generated_cover_rejects_link_without_overwriting_target)` — 'This account cannot create symbolic links'
- `test_predictable_old_temporary_link_is_never_followed (test_audit_media.GeneratedCoverIsolationTests.test_predictable_old_temporary_link_is_never_followed)` — 'This account cannot create symbolic links'
- `test_reset_never_touches_renamed_final_or_outside_file (test_intake.TransferTests.test_reset_never_touches_renamed_final_or_outside_file)` — 'Symlink creation unavailable'
- `test_linked_ancestor_is_rejected_before_creating_outside_directories (test_locking.LockFileIntegrityTests.test_linked_ancestor_is_rejected_before_creating_outside_directories)` — 'This account cannot create symbolic links'
- `test_symlink_never_changes_empty_external_file (test_locking.LockFileIntegrityTests.test_symlink_never_changes_empty_external_file)` — 'This account cannot create symbolic links'
- `test_database_alias_added_after_initialization_is_rejected_on_resume (test_profile_isolation.ProfileIsolationTests.test_database_alias_added_after_initialization_is_rejected_on_resume)` — 'This Windows user cannot create test symlinks'
- `  test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection (test_profile_isolation.ProfileIsolationTests.test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection) (phase='constructor', suffix='-wal')` — 'This Windows user cannot create test symlinks'
- `  test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection (test_profile_isolation.ProfileIsolationTests.test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection) (phase='constructor', suffix='-shm')` — 'This Windows user cannot create test symlinks'
- `  test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection (test_profile_isolation.ProfileIsolationTests.test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection) (phase='constructor', suffix='-journal')` — 'This Windows user cannot create test symlinks'
- `  test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection (test_profile_isolation.ProfileIsolationTests.test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection) (phase='connection', suffix='-wal')` — 'This Windows user cannot create test symlinks'
- `  test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection (test_profile_isolation.ProfileIsolationTests.test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection) (phase='connection', suffix='-shm')` — 'This Windows user cannot create test symlinks'
- `  test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection (test_profile_isolation.ProfileIsolationTests.test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection) (phase='connection', suffix='-journal')` — 'This Windows user cannot create test symlinks'
- `test_sample_root_directory_alias_is_refused (test_profile_isolation.ProfileIsolationTests.test_sample_root_directory_alias_is_refused)` — 'This Windows user cannot create test symlinks'
- `test_symlinked_sample_database_cannot_resume_production (test_profile_isolation.ProfileIsolationTests.test_symlinked_sample_database_cannot_resume_production)` — 'This Windows user cannot create test symlinks'
- `test_symbolic_cover_files_and_directories_are_not_followed_or_overwritten (test_publishing.PublishingTests.test_symbolic_cover_files_and_directories_are_not_followed_or_overwritten)` — 'Symbolic links unavailable on this OS/account'
- `test_cleanup_and_manifest_write_reject_replaced_sample_symlink (test_samples.FilesystemSafetyTests.test_cleanup_and_manifest_write_reject_replaced_sample_symlink)` — 'Directory symlinks unavailable; native pinned-handle test covers Windows rename'
- `test_cleanup_and_write_reject_linked_ancestor_even_when_leaf_is_plain_directory (test_samples.FilesystemSafetyTests.test_cleanup_and_write_reject_linked_ancestor_even_when_leaf_is_plain_directory)` — 'Directory symlinks unavailable; native pinned-handle test covers Windows rename'
- `test_cleanup_rechecks_scope_between_each_finite_file (test_samples.FilesystemSafetyTests.test_cleanup_rechecks_scope_between_each_finite_file)` — 'Windows pinned directories prevent replacement; covered separately'
- `test_failed_run_cannot_clean_or_write_through_replacement_folder (test_samples.FilesystemSafetyTests.test_failed_run_cannot_clean_or_write_through_replacement_folder)` — 'Windows pinned directories prevent replacement; covered separately'
- `test_manifest_swap_just_before_commit_preserves_original_and_outside (test_samples.FilesystemSafetyTests.test_manifest_swap_just_before_commit_preserves_original_and_outside)` — 'Windows pinned directories prevent replacement; covered separately'
- `test_media_subprocess_cwd_stays_in_original_scope_after_path_swap (test_samples.FilesystemSafetyTests.test_media_subprocess_cwd_stays_in_original_scope_after_path_swap)` — 'POSIX descriptor cwd; Windows pins prevent directory rename'
- `test_plain_directory_replacement_is_rejected_by_identity (test_samples.FilesystemSafetyTests.test_plain_directory_replacement_is_rejected_by_identity)` — 'Windows pinned directories prevent replacement; covered separately'
- `test_symlinked_sample_root_is_rejected (test_samples.PlanningTests.test_symlinked_sample_root_is_rejected)` — 'Symlinks unavailable'
- `test_traversal_symlinks_and_corrupt_manifests_never_expose_foreign_bytes (test_samples.PlanningTests.test_traversal_symlinks_and_corrupt_manifests_never_expose_foreign_bytes)` — 'Symlinks unavailable'
- `test_install_refuses_log_directory_link_before_mutating_registry (test_startup.StartupTests.test_install_refuses_log_directory_link_before_mutating_registry)` — 'This Windows user cannot create test symlinks'
- `test_lock_file_link_is_rejected_without_touching_target (test_startup.StartupTests.test_lock_file_link_is_rejected_without_touching_target)` — 'This Windows user cannot create test symlinks'
- `test_log_file_and_backup_links_are_rejected (test_startup.StartupTests.test_log_file_and_backup_links_are_rejected)` — 'This Windows user cannot create test symlinks'
- `test_directory_swap_after_last_database_check_is_rejected (test_storage.StorageTests.test_directory_swap_after_last_database_check_is_rejected)` — 'POSIX directory rename; Windows pins prevent this mutation'
- `test_existing_output_source_alias_is_protected (test_storage.StorageTests.test_existing_output_source_alias_is_protected)` — 'This account or filesystem cannot create symbolic links'
- `test_linked_jobs_parent_does_not_get_traversed (test_storage.StorageTests.test_linked_jobs_parent_does_not_get_traversed)` — 'This account or filesystem cannot create symbolic links'
- `test_output_symlink_never_deletes_external_bytes (test_storage.StorageTests.test_output_symlink_never_deletes_external_bytes)` — 'This account or filesystem cannot create symbolic links'
- `test_swapped_job_directory_after_plan_is_not_followed (test_storage.StorageTests.test_swapped_job_directory_after_plan_is_not_followed)` — 'This account or filesystem cannot create symbolic links'
- `test_symlink_swap_at_atomic_rename_is_quarantined_without_deleting_target (test_storage.StorageTests.test_symlink_swap_at_atomic_rename_is_quarantined_without_deleting_target)` — 'POSIX quarantine regression; Windows uses handle disposition'

## Linux atlamaları

- `test_real_client_uses_only_plain_handler_and_an_empty_cookie_jar (test_kick_vod.KickVODTests.test_real_client_uses_only_plain_handler_and_an_empty_cookie_jar)` — 'yt-dlp not installed'
- `test_wrapped_download_disk_full_is_recognized_but_text_and_other_io_errors_are_not (test_kick_vod.KickVODTests.test_wrapped_download_disk_full_is_recognized_but_text_and_other_io_errors_are_not)` — 'yt-dlp dependency not installed'
- `test_windows_scope_prevents_folder_and_ancestor_rename (test_samples.FilesystemSafetyTests.test_windows_scope_prevents_folder_and_ancestor_rename)` — 'Windows directory-sharing regression'
- `test_windows_directory_data_access_pins_leaf_and_ancestors (test_storage.StorageTests.test_windows_directory_data_access_pins_leaf_and_ancestors)` — 'Windows directory sharing must be checked natively'
- `test_windows_real_path_and_read_handle_fingerprints_match_after_metadata_change (test_storage.StorageTests.test_windows_real_path_and_read_handle_fingerprints_match_after_metadata_change)` — 'Windows lstat/fstat interoperability regression'
- `test_windows_verified_handle_prevents_same_size_write_after_hash (test_storage.StorageTests.test_windows_verified_handle_prevents_same_size_write_after_hash)` — 'Windows verified-handle sharing regression'
- `test_authorize_bad_explicit_id_or_handle_lookup_failure_preserves_token (test_youtube.YouTubeProtocolTests.test_authorize_bad_explicit_id_or_handle_lookup_failure_preserves_token)` — 'Google OAuth SDK is not installed; no package download in offline QA'
- `test_authorize_checks_handle_before_replacing_existing_token (test_youtube.YouTubeProtocolTests.test_authorize_checks_handle_before_replacing_existing_token)` — 'Google OAuth SDK is not installed; no package download in offline QA'
- `test_authorize_resolves_unknown_id_from_matching_handle (test_youtube.YouTubeProtocolTests.test_authorize_resolves_unknown_id_from_matching_handle)` — 'Google OAuth SDK is not installed; no package download in offline QA'
