package ru.gerrockz.kagi.storage

import androidx.room.TypeConverter
import ru.gerrockz.kagi.parser.ServerKind

/** ServerKind <-> имя enum в колонке БД (явный конвертер вместо встроенного Room). */
class StorageConverters {

    @TypeConverter
    fun serverKindToString(kind: ServerKind): String = kind.name

    @TypeConverter
    fun stringToServerKind(value: String): ServerKind = ServerKind.valueOf(value)
}
