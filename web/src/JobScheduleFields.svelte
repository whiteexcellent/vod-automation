<script lang="ts">
  let { lang, priority = $bindable(0), localTime = $bindable(''), valid = $bindable(true), disabled = false }:
    { lang: 'tr' | 'en'; priority?: number; localTime?: string; valid?: boolean; disabled?: boolean } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
</script>

<div class="schedule-fields">
  <label>{t('Priority', 'Öncelik')}
    <select bind:value={priority} {disabled}>
      <option value={-1}>{t('Low', 'Düşük')}</option>
      <option value={0}>{t('Normal', 'Normal')}</option>
      <option value={1}>{t('High', 'Yüksek')}</option>
    </select>
  </label>
  <label>{t('Earliest start (local time)', 'En erken başlangıç (yerel saat)')}
    <input type="datetime-local" step="0.001" bind:value={localTime} {disabled}
      oninput={event => valid = event.currentTarget.validity.valid}
      onchange={event => valid = event.currentTarget.validity.valid} />
  </label>
</div>

<style>
  .schedule-fields { display: flex; flex-wrap: wrap; gap: .75rem; margin: .5rem 0; }
  label { display: grid; gap: .25rem; }
</style>
