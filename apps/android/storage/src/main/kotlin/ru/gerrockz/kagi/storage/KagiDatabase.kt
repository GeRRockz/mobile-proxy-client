package ru.gerrockz.kagi.storage

import android.content.Context
import androidx.room.Database
import androidx.room.Room
import androidx.room.RoomDatabase
import androidx.room.TypeConverters

@Database(
    entities = [SubscriptionEntity::class, ServerEntity::class],
    version = 1,
    exportSchema = false,
)
@TypeConverters(StorageConverters::class)
abstract class KagiDatabase : RoomDatabase() {

    abstract fun subscriptionDao(): SubscriptionDao
    abstract fun serverDao(): ServerDao

    companion object {
        private const val DB_NAME = "kagi.db"

        fun build(context: Context): KagiDatabase =
            Room.databaseBuilder(context, KagiDatabase::class.java, DB_NAME).build()
    }
}
